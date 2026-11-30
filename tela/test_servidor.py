"""Testes da tela do MeuWhats (servidor.py).

Nunca toca nos bancos reais de whatsapp-bridge/store nem na ponte de verdade (porta 8741):
tudo roda sobre bancos de mentira numa pasta temporária e uma ponte falsa numa porta livre.

Rodar:  uv --directory whatsapp-mcp-server run python -m unittest discover -s ../tela -v
"""
import contextlib
import hashlib
import http.client
import io
import json
import os
import socket
import sqlite3
import struct
import sys
import tempfile
import threading
import time
import types
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import servidor  # noqa: E402
import whatsapp as wa  # noqa: E402  (o servidor já pôs a pasta dele no sys.path)

HOST_BOM = f"127.0.0.1:{servidor.PORTA}"

# Pessoa gravada de dois jeitos: por telefone e por LID.
TEL = "5521988887777"
LID = "111222333"
JID_TEL = f"{TEL}@s.whatsapp.net"
JID_LID = f"{LID}@lid"
# Grupo e quem fala nele (por LID, com nome na agenda).
GRUPO = "120363000000000001@g.us"
TEL_MARIA = "5521933332222"
LID_MARIA = "444555666"
# Outra pessoa, sem LID.
TEL_ANA = "5511955554444"
JID_ANA = f"{TEL_ANA}@s.whatsapp.net"


def no_disco(mid: str, nome: str) -> str:
    """Nome que a ponte dá à mídia, calculado aqui à parte: <24 hex do sha256 do id>_<nome>."""
    return hashlib.sha256(mid.encode("utf-8")).hexdigest()[:24] + "_" + nome


def porta_livre() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


PONTE_LIGADA_ORIGINAL = servidor.ponte_ligada

# ---------------------------------------------------------------- ponte falsa

class PonteFalsa(BaseHTTPRequestHandler):
    chamadas = []          # (caminho, corpo)
    respostas = {}         # caminho -> (status, corpo dict ou str)
    ao_baixar = None       # chamado no /download, antes de responder (simula o arquivo baixado)
    atraso = 0             # segundos antes de responder (simula a ponte travada)
    cortar = 0             # quantas próximas chamadas cortar com RST, sem responder
    token = None           # com valor, exige "Authorization: Bearer <token>" (como a ponte nova)
    autorizacoes = []      # o cabeçalho Authorization de cada chamada (None = sem)

    def log_message(self, *args):
        pass

    def do_POST(self):
        tamanho = int(self.headers.get("Content-Length", "0"))
        corpo = json.loads(self.rfile.read(tamanho) or b"{}")
        caminho = self.path[len("/api"):] if self.path.startswith("/api") else self.path
        PonteFalsa.chamadas.append((caminho, corpo))
        PonteFalsa.autorizacoes.append(self.headers.get("Authorization"))
        if PonteFalsa.token is not None and self.headers.get("Authorization") != f"Bearer {PonteFalsa.token}":
            dado = b"token ausente ou errado"
            self.send_response(401)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(dado)))
            self.end_headers()
            self.wfile.write(dado)
            return
        if PonteFalsa.cortar:
            PonteFalsa.cortar -= 1
            # SO_LINGER 0: fecha com RST, como o Windows fazia com a ponte de antes
            self.connection.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
            self.close_connection = True
            self.connection.close()
            return
        if caminho == "/download" and PonteFalsa.ao_baixar:
            PonteFalsa.ao_baixar()
        if PonteFalsa.atraso:
            time.sleep(PonteFalsa.atraso)
        status, resposta = PonteFalsa.respostas.get(caminho, (404, {"success": False, "message": "?"}))
        dado = resposta if isinstance(resposta, str) else json.dumps(resposta)
        dado = dado.encode("utf-8")
        try:
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(dado)))
            self.end_headers()
            self.wfile.write(dado)
        except OSError:
            pass  # quem chamou já desistiu (teste de tempo esgotado)


# ---------------------------------------------------------------- bancos de mentira

def criar_bancos(store: str):
    os.makedirs(store, exist_ok=True)
    with sqlite3.connect(os.path.join(store, "messages.db")) as c:
        c.executescript("""
            CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
            CREATE TABLE messages (
                id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TEXT, is_from_me BOOLEAN,
                media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB,
                file_enc_sha256 BLOB, file_length INTEGER, PRIMARY KEY (id, chat_jid)
            );
        """)
        c.executemany("INSERT INTO chats VALUES (?, ?, ?)", [
            (JID_TEL, TEL, "2026-11-20 10:00:00-03:00"),
            (JID_LID, None, "2026-11-26 21:22:36-03:00"),
            (GRUPO, "Família Silva", "2026-11-25 09:00:00-03:00"),
            (JID_ANA, "Ana Paula", "2026-11-01 08:00:00-03:00"),
            ("status@broadcast", None, "2026-11-29 08:00:00-03:00"),
        ])
        msgs = [
            # pessoa: forma telefone (antigas) e forma LID (novas)
            ("t1", JID_TEL, TEL, "oi antigo", "2026-11-20 09:00:00-03:00", 0, None, None),
            ("t2", JID_TEL, TEL, "segunda antiga", "2026-11-20 10:00:00-03:00", 1, None, None),
            ("l1", JID_LID, LID, "oi novo", "2026-11-26 21:00:00-03:00", 0, None, None),
            ("l2", JID_LID, LID, "", "2026-11-26 21:22:36-03:00", 0, "image", "foto.jpg"),
            # grupo: a última é da Maria (por LID)
            ("g1", GRUPO, TEL, "bom dia grupo", "2026-11-25 08:00:00-03:00", 0, None, None),
            ("g2", GRUPO, f"{LID_MARIA}@lid", "café às 9", "2026-11-25 09:00:00-03:00", 0, None, None),
            # Ana
            ("a1", JID_ANA, TEL_ANA, "reunião amanhã", "2026-11-01 08:00:00-03:00", 0, None, None),
            ("a2", JID_ANA, TEL_ANA, "", "2026-11-01 07:00:00-03:00", 0, "document", r"..\..\..\..\segredo.txt"),
            ("a3", JID_ANA, TEL_ANA, "", "2026-11-01 07:30:00-03:00", 0, "audio", "voz.ogg"),
            ("status1", "status@broadcast", TEL, "status", "2026-11-29 08:00:00-03:00", 0, None, None),
        ]
        c.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename) "
            "VALUES (?, ?, ?, ?, ?, ?, ?, ?)", msgs)
    c.close()
    with sqlite3.connect(os.path.join(store, "whatsapp.db")) as c:
        c.executescript("""
            CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE);
            CREATE TABLE whatsmeow_contacts (
                our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT, push_name TEXT,
                business_name TEXT, PRIMARY KEY (our_jid, their_jid)
            );
        """)
        c.executemany("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", [(LID, TEL), (LID_MARIA, TEL_MARIA)])
        c.executemany(
            "INSERT INTO whatsmeow_contacts (our_jid, their_jid, full_name, push_name, business_name) "
            "VALUES ('eu', ?, ?, ?, ?)", [
                (JID_TEL, "João Silva", "Joãozinho", None),
                (f"{TEL_MARIA}@s.whatsapp.net", None, "Maria", None),
            ])
    c.close()


class Base(unittest.TestCase):
    """Cada teste ganha uma pasta nova, bancos novos e uma ponte falsa."""

    @classmethod
    def setUpClass(cls):
        PonteFalsa.chamadas = []
        cls.ponte = ThreadingHTTPServer(("127.0.0.1", 0), PonteFalsa)
        cls.ponte_url = f"http://127.0.0.1:{cls.ponte.server_address[1]}/api"
        threading.Thread(target=cls.ponte.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.ponte.shutdown()
        cls.ponte.server_close()

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(self.tmp.cleanup)
        raiz = os.path.realpath(self.tmp.name)
        self.raiz = raiz
        self.store = os.path.join(raiz, "store")
        criar_bancos(self.store)
        self.conf = os.path.join(raiz, "envio.conf")
        self.escrever_conf("texto")

        guardados = {
            (servidor, "STORE"): servidor.STORE,
            (servidor, "MENSAGENS_DB"): servidor.MENSAGENS_DB,
            (servidor, "ENVIO_CONF"): servidor.ENVIO_CONF,
            (servidor, "PONTE"): servidor.PONTE,
            (servidor, "TEMPO_ENVIO"): servidor.TEMPO_ENVIO,
            (servidor, "ponte_ligada"): servidor.ponte_ligada,
            (wa, "CONTACTS_DB_PATH"): wa.CONTACTS_DB_PATH,
            (wa, "MESSAGES_DB_PATH"): wa.MESSAGES_DB_PATH,
            (wa, "API_TOKEN_PATH"): wa.API_TOKEN_PATH,
            (wa, "WHATSAPP_API_BASE_URL"): wa.WHATSAPP_API_BASE_URL,
        }
        servidor.STORE = self.store
        servidor.MENSAGENS_DB = os.path.join(self.store, "messages.db")
        servidor.ENVIO_CONF = self.conf
        servidor.PONTE = self.ponte_url
        servidor.ponte_ligada = lambda: True
        wa.CONTACTS_DB_PATH = os.path.join(self.store, "whatsapp.db")
        wa.MESSAGES_DB_PATH = servidor.MENSAGENS_DB
        wa.API_TOKEN_PATH = os.path.join(self.store, "api_token")   # não existe: ponte antiga
        wa.WHATSAPP_API_BASE_URL = self.ponte_url
        wa._agenda_cache.update(at=0.0, agenda=None)
        wa._token.update(lido=False, valor=None)
        # O token de verdade, se estiver no ambiente, não entra nos testes.
        ambiente = mock.patch.dict(os.environ)
        ambiente.start()
        self.addCleanup(ambiente.stop)
        os.environ.pop("WHATSAPP_BRIDGE_TOKEN", None)

        def restaurar():
            for (mod, nome), valor in guardados.items():
                setattr(mod, nome, valor)
            wa._agenda_cache.update(at=0.0, agenda=None)
            wa._token.update(lido=False, valor=None)
        self.addCleanup(restaurar)

        PonteFalsa.chamadas = []
        PonteFalsa.respostas = {}
        PonteFalsa.ao_baixar = None
        PonteFalsa.atraso = 0
        PonteFalsa.cortar = 0
        PonteFalsa.token = None
        PonteFalsa.autorizacoes = []

        # Trava: nada deste teste aponta para a pasta real da ponte.
        for caminho in (servidor.MENSAGENS_DB, wa.CONTACTS_DB_PATH, servidor.STORE, wa.API_TOKEN_PATH,
                        wa.MESSAGES_DB_PATH):
            self.assertTrue(caminho.startswith(raiz), caminho)

    def escrever_conf(self, modo: str):
        with open(self.conf, "w", encoding="utf-8") as f:
            f.write("# comentário\n\n" + modo + "\n")

    def gravar(self, *msgs, chats=()):
        """Acrescenta conversas e mensagens (id, chat, sender, texto, quando, de_mim, midia, arquivo)."""
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.executemany("INSERT OR IGNORE INTO chats VALUES (?, ?, ?)", chats)
            c.executemany(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename) "
                "VALUES (?, ?, ?, ?, ?, ?, ?, ?)", msgs)
        c.close()


# ---------------------------------------------------------------- consultas

class TestConversas(Base):
    def test_mesma_pessoa_por_lid_e_telefone_vira_uma_conversa(self):
        lista = servidor.conversas("")
        chaves = [i["chave"] for i in lista]
        self.assertEqual(chaves.count(f"p:{TEL}"), 1)
        self.assertNotIn(JID_TEL, chaves)
        self.assertNotIn(JID_LID, chaves)
        item = next(i for i in lista if i["chave"] == f"p:{TEL}")
        self.assertEqual(item["nome"], "João Silva")
        self.assertEqual(item["telefone"], "+55 21 98888-7777")
        self.assertEqual(item["quando"], "2026-11-26 21:22:36-03:00")
        self.assertEqual(item["texto"], "📷 Foto")   # a mais nova (pelo LID) é uma foto sem texto
        self.assertFalse(item["grupo"])
        self.assertIsNone(item["autor"])

    def test_conversa_sem_mensagem_nao_aparece(self):
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.execute("INSERT INTO chats VALUES ('5521977776666@s.whatsapp.net', NULL, '2026-11-28 10:00:00-03:00')")
        c.close()
        chaves = [i["chave"] for i in servidor.conversas("")]
        self.assertNotIn("p:5521977776666", chaves)

    def test_sem_nome_mostra_telefone_legivel(self):
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.execute("INSERT INTO chats VALUES ('5521977776666@s.whatsapp.net', '5521977776666', '2026-11-28 10:00:00-03:00')")
            c.execute("INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) "
                      "VALUES ('n1', '5521977776666@s.whatsapp.net', '5521977776666', 'oi', '2026-11-28 10:00:00-03:00', 0)")
        c.close()
        item = next(i for i in servidor.conversas("") if i["chave"] == "p:5521977776666")
        self.assertEqual(item["nome"], "+55 21 97777-6666")

    def test_telefone_legivel(self):
        self.assertEqual(servidor.telefone_legivel("5521999990000"), "+55 21 99999-0000")
        self.assertEqual(servidor.telefone_legivel("552133334444"), "+55 21 3333-4444")
        self.assertEqual(servidor.telefone_legivel("186694393438327"), "186694393438327")
        self.assertEqual(servidor.telefone_legivel("14155550000"), "14155550000")

    def test_previa_mais_nova_mesmo_se_o_telefone_vier_depois(self):
        # A forma por telefone passa a ter a mensagem mais nova.
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.execute("INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) "
                      "VALUES ('t3', ?, ?, 'mais nova de todas', '2026-11-27 08:00:00-03:00', 1)", [JID_TEL, TEL])
        c.close()
        item = next(i for i in servidor.conversas("") if i["chave"] == f"p:{TEL}")
        self.assertEqual(item["texto"], "mais nova de todas")
        self.assertTrue(item["deMim"])
        self.assertEqual(item["quando"], "2026-11-27 08:00:00-03:00")

    def test_ordem_mais_recente_primeiro_e_broadcast_fora(self):
        chaves = [i["chave"] for i in servidor.conversas("")]
        self.assertEqual(chaves, [f"p:{TEL}", GRUPO, f"p:{TEL_ANA}"])

    def test_grupo_mostra_nome_de_quem_falou(self):
        item = next(i for i in servidor.conversas("") if i["chave"] == GRUPO)
        self.assertTrue(item["grupo"])
        self.assertEqual(item["nome"], "Família Silva")
        self.assertEqual(item["texto"], "café às 9")
        # LID -> telefone -> nome de perfil: não salvo, vem com "~" e o telefone
        self.assertEqual(item["autor"], "~ Maria")
        self.assertIs(item["autorSalvo"], False)
        self.assertEqual(item["autorTelefone"], "+55 21 93333-2222")
        self.assertNotIn("telefone", item)
        self.assertIsNone(item["salvo"])                # grupo: o nome é o assunto, fica como está

    def test_filtro_por_nome(self):
        self.assertEqual([i["chave"] for i in servidor.conversas("joão")], [f"p:{TEL}"])
        self.assertEqual([i["chave"] for i in servidor.conversas("FAMÍLIA")], [GRUPO])
        self.assertEqual([i["chave"] for i in servidor.conversas("ana")], [f"p:{TEL_ANA}"])
        self.assertEqual(servidor.conversas("ninguém com esse nome"), [])

    def test_filtro_por_telefone(self):
        self.assertEqual([i["chave"] for i in servidor.conversas("98888")], [f"p:{TEL}"])

    def test_pode_responder_so_pessoa_e_grupo(self):
        self.gravar(("n1", "120363999@newsletter", "120363999@newsletter", "notícia", "2026-11-28 10:00:00-03:00",
                     0, None, None), chats=[("120363999@newsletter", "Canal", "2026-11-28 10:00:00-03:00")])
        itens = {i["chave"]: i["podeResponder"] for i in servidor.conversas("")}
        self.assertEqual(itens, {f"p:{TEL}": True, GRUPO: True, f"p:{TEL_ANA}": True,
                                 "120363999@newsletter": False})

    def test_lid_sem_telefone_fica_oculto(self):
        self.gravar(("o1", "999888777@lid", "999888777@lid", "oi", "2026-11-28 10:00:00-03:00", 0, None, None),
                    chats=[("999888777@lid", "999888777", "2026-11-28 10:00:00-03:00")])
        item = next(i for i in servidor.conversas("") if i["chave"] == "p:999888777")
        self.assertIsNone(item["telefone"])
        self.assertTrue(item["oculto"])
        self.assertEqual(item["nome"], "Número oculto")
        self.assertTrue(item["podeResponder"])
        # quem tem telefone continua com ele formatado
        joao = next(i for i in servidor.conversas("") if i["chave"] == f"p:{TEL}")
        self.assertEqual((joao["telefone"], joao["oculto"]), ("+55 21 98888-7777", False))

    def test_lid_sem_telefone_com_nome_na_agenda(self):
        self.gravar(("o1", "999888777@lid", "999888777@lid", "oi", "2026-11-28 10:00:00-03:00", 0, None, None),
                    chats=[("999888777@lid", None, "2026-11-28 10:00:00-03:00")])
        with sqlite3.connect(wa.CONTACTS_DB_PATH) as c:
            c.execute("INSERT INTO whatsmeow_contacts (our_jid, their_jid, push_name) VALUES ('eu', '999888777@lid', 'Bia')")
        c.close()
        item = next(i for i in servidor.conversas("") if i["chave"] == "p:999888777")
        self.assertEqual((item["nome"], item["telefone"], item["oculto"]), ("~ Bia", None, True))
        self.assertIs(item["salvo"], False)

    def test_autor_de_grupo_com_lid_sem_telefone(self):
        self.gravar(("g3", GRUPO, "777666555@lid", "quem sou eu", "2026-11-25 10:00:00-03:00", 0, None, None))
        item = next(i for i in servidor.conversas("") if i["chave"] == GRUPO)
        self.assertEqual(item["autor"], "Número oculto")
        msgs = servidor.mensagens(GRUPO)
        self.assertEqual(msgs[-1]["autor"], "Número oculto")


class TestNomeSalvo(Base):
    """Só o nome da agenda do dono (full_name/first_name) é "salvo". Nome de perfil e de empresa
    a própria pessoa escolhe: aparece com "~" e o telefone, como no app do WhatsApp."""
    ESTRANHO = "5521944443333"
    JID_ESTRANHO = f"{ESTRANHO}@s.whatsapp.net"

    def contato(self, jid, full=None, push=None, business=None, first=None):
        with sqlite3.connect(wa.CONTACTS_DB_PATH) as c:
            c.execute("INSERT OR REPLACE INTO whatsmeow_contacts (our_jid, their_jid, first_name, full_name, push_name, "
                      "business_name) VALUES ('eu', ?, ?, ?, ?, ?)", [jid, first, full, push, business])
        c.close()
        wa._agenda_cache.update(at=0.0, agenda=None)

    def conversa_do_estranho(self, nome_guardado):
        self.gravar(("e1", self.JID_ESTRANHO, self.ESTRANHO, "oi, sou eu", "2026-11-29 10:00:00-03:00", 0, None, None),
                    chats=[(self.JID_ESTRANHO, nome_guardado, "2026-11-29 10:00:00-03:00")])
        return next(i for i in servidor.conversas("") if i["chave"] == f"p:{self.ESTRANHO}")

    def test_estranho_com_nome_de_perfil_ganha_til_e_telefone(self):
        self.contato(self.JID_ESTRANHO, push="Mãe")
        item = self.conversa_do_estranho("Mãe")   # a ponte congelou o nome de perfil em chats.name
        self.assertEqual(item["nome"], "~ Mãe")
        self.assertIs(item["salvo"], False)
        self.assertEqual(item["telefone"], "+55 21 94444-3333")

    def test_estranho_com_o_mesmo_nome_de_um_contato_salvo_nao_fica_igual(self):
        self.contato(self.JID_ESTRANHO, push="João Silva")
        item = self.conversa_do_estranho("João Silva")
        joao = next(i for i in servidor.conversas("") if i["chave"] == f"p:{TEL}")
        self.assertEqual((joao["nome"], joao["salvo"]), ("João Silva", True))
        self.assertEqual((item["nome"], item["salvo"]), ("~ João Silva", False))

    def test_nome_guardado_na_conversa_sem_agenda_nao_vale_como_salvo(self):
        ana = next(i for i in servidor.conversas("") if i["chave"] == f"p:{TEL_ANA}")
        self.assertEqual((ana["nome"], ana["salvo"], ana["telefone"]), ("~ Ana Paula", False, "+55 11 95555-4444"))

    def test_nome_guardado_diferente_do_salvo_perde_para_a_agenda(self):
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.execute("UPDATE chats SET name = 'Joãozinho' WHERE jid = ?", [JID_TEL])
        c.close()
        joao = next(i for i in servidor.conversas("") if i["chave"] == f"p:{TEL}")
        self.assertEqual((joao["nome"], joao["salvo"]), ("João Silva", True))

    def test_nome_de_perfil_da_agenda_ganha_do_guardado(self):
        self.contato(self.JID_ESTRANHO, push="Nome novo")
        self.assertEqual(self.conversa_do_estranho("Nome velho")["nome"], "~ Nome novo")

    def test_nome_de_empresa_nao_e_salvo(self):
        self.contato(self.JID_ESTRANHO, business="Banco Confiável")
        item = self.conversa_do_estranho(None)
        self.assertEqual((item["nome"], item["salvo"]), ("~ Banco Confiável", False))

    def test_first_name_e_salvo(self):
        self.contato(self.JID_ESTRANHO, first="Tia Rosa", push="Rosinha")
        item = self.conversa_do_estranho("Rosinha")
        self.assertEqual((item["nome"], item["salvo"]), ("Tia Rosa", True))

    def test_sem_nome_nenhum_fica_o_telefone(self):
        item = self.conversa_do_estranho(self.ESTRANHO)
        self.assertEqual((item["nome"], item["salvo"], item["telefone"]),
                         ("+55 21 94444-3333", False, "+55 21 94444-3333"))

    def test_filtro_por_nome_continua_achando(self):
        self.contato(self.JID_ESTRANHO, push="Mãe")
        self.conversa_do_estranho("Mãe")
        self.assertEqual([i["chave"] for i in servidor.conversas("mãe")], [f"p:{self.ESTRANHO}"])
        self.assertEqual([i["chave"] for i in servidor.conversas("94444")], [f"p:{self.ESTRANHO}"])

    def test_busca_de_mensagem_marca_a_conversa(self):
        self.contato(self.JID_ESTRANHO, push="Mãe")
        self.conversa_do_estranho("Mãe")
        res = servidor.busca("sou eu")
        self.assertEqual([(m["conversa"], m["conversaSalva"]) for m in res], [("~ Mãe", False)])
        res = servidor.busca("oi antigo")
        self.assertEqual([(m["conversa"], m["conversaSalva"]) for m in res], [("João Silva", True)])

    def test_autor_de_grupo_sem_nome_nenhum(self):
        self.gravar(("g4", GRUPO, self.ESTRANHO, "quem?", "2026-11-25 10:00:00-03:00", 0, None, None))
        m = servidor.mensagens(GRUPO)[-1]
        self.assertEqual((m["autor"], m["autorSalvo"], m["autorTelefone"]),
                         ("+55 21 94444-3333", False, "+55 21 94444-3333"))

    def test_autor_de_grupo_oculto_nao_tem_telefone(self):
        self.gravar(("g3", GRUPO, "777666555@lid", "quem sou eu", "2026-11-25 10:00:00-03:00", 0, None, None))
        m = servidor.mensagens(GRUPO)[-1]
        self.assertEqual((m["autor"], m["autorSalvo"], m["autorTelefone"]), ("Número oculto", False, None))

    def test_autor_de_grupo_com_perfil_pelo_lid(self):
        # Contato gravado só pelo LID, com nome de perfil: o "~" vale também aí.
        self.contato("777666555@lid", push="Chefe")
        self.gravar(("g3", GRUPO, "777666555@lid", "manda o pix", "2026-11-25 10:00:00-03:00", 0, None, None))
        m = servidor.mensagens(GRUPO)[-1]
        self.assertEqual((m["autor"], m["autorSalvo"], m["autorTelefone"]), ("~ Chefe", False, None))
        item = next(i for i in servidor.conversas("") if i["chave"] == GRUPO)
        self.assertEqual((item["autor"], item["autorSalvo"]), ("~ Chefe", False))

    def test_minha_mensagem_no_grupo_sem_autor(self):
        self.gravar(("g5", GRUPO, TEL, "eu mesmo", "2026-11-25 11:00:00-03:00", 1, None, None))
        m = servidor.mensagens(GRUPO)[-1]
        self.assertEqual({k: m[k] for k in ("autor", "autorSalvo", "autorTelefone", "autorId")},
                         {"autor": None, "autorSalvo": None, "autorTelefone": None, "autorId": None})


class TestMensagens(Base):
    def test_junta_as_duas_formas_em_ordem_crescente(self):
        msgs = servidor.mensagens(f"p:{TEL}", limite=60)
        self.assertEqual([m["id"] for m in msgs], ["t1", "t2", "l1", "l2"])
        self.assertEqual(msgs[3]["midia"], "image")
        self.assertEqual(msgs[3]["arquivo"], "foto.jpg")
        self.assertTrue(msgs[1]["deMim"])
        self.assertIsNone(msgs[0]["autor"])  # conversa individual: sem autor

    def test_limite_traz_as_mais_novas(self):
        msgs = servidor.mensagens(f"p:{TEL}", limite=2)
        self.assertEqual([m["id"] for m in msgs], ["l1", "l2"])

    def test_paginar_com_antes(self):
        msgs = servidor.mensagens(f"p:{TEL}", antes="2026-11-26 21:00:00-03:00", limite=2)
        self.assertEqual([m["id"] for m in msgs], ["t1", "t2"])
        msgs = servidor.mensagens(f"p:{TEL}", antes="2026-11-26 21:00:00-03:00", limite=1)
        self.assertEqual([m["id"] for m in msgs], ["t2"])

    def test_paginar_com_antes_e_antes_id_no_mesmo_segundo(self):
        mesmo = "2026-11-20 10:00:00-03:00"   # o mesmo horário da t2
        self.gravar(("s1", JID_TEL, TEL, "s", mesmo, 0, None, None), ("u1", JID_TEL, TEL, "u", mesmo, 0, None, None))
        tudo = servidor.mensagens(f"p:{TEL}")
        self.assertEqual([m["id"] for m in tudo], ["t1", "s1", "t2", "u1", "l1", "l2"])
        # a página parou na u1: as anteriores incluem as do mesmo segundo com id menor
        msgs = servidor.mensagens(f"p:{TEL}", antes=mesmo, antes_id="u1", limite=2)
        self.assertEqual([m["id"] for m in msgs], ["s1", "t2"])
        msgs = servidor.mensagens(f"p:{TEL}", antes=mesmo, antes_id="s1", limite=60)
        self.assertEqual([m["id"] for m in msgs], ["t1"])
        # sem antesId: só o horário (como antes)
        msgs = servidor.mensagens(f"p:{TEL}", antes=mesmo, limite=60)
        self.assertEqual([m["id"] for m in msgs], ["t1"])

    def test_seq_e_o_rowid(self):
        msgs = servidor.mensagens(f"p:{TEL}")
        self.assertEqual([m["seq"] for m in msgs], [1, 2, 3, 4])

    def test_desde_pega_mensagem_que_chegou_depois_com_horario_antigo(self):
        ultima = max(m["seq"] for m in servidor.mensagens(f"p:{TEL}"))
        self.assertEqual(servidor.mensagens(f"p:{TEL}", desde=ultima), [])
        # chega agora (rowid maior) uma mensagem de horário mais antigo, e uma de outra conversa
        self.gravar(("t0", JID_TEL, TEL, "atrasada", "2026-11-19 08:00:00-03:00", 0, None, None),
                    ("a9", JID_ANA, TEL_ANA, "outra", "2026-11-30 08:00:00-03:00", 0, None, None),
                    ("l3", JID_LID, LID, "nova", "2026-11-30 09:00:00-03:00", 0, None, None))
        msgs = servidor.mensagens(f"p:{TEL}", desde=ultima)
        self.assertEqual([m["id"] for m in msgs], ["t0", "l3"])   # na ordem do horário
        self.assertTrue(all(m["seq"] > ultima for m in msgs))

    def test_desde_com_limite_nao_pula_nenhuma(self):
        ultima = max(m["seq"] for m in servidor.mensagens(f"p:{TEL}"))
        self.gravar(("l3", JID_LID, LID, "gravada 1º, horário novo", "2026-11-30 09:00:00-03:00", 0, None, None),
                    ("t0", JID_TEL, TEL, "gravada 2º, horário velho", "2026-11-19 08:00:00-03:00", 0, None, None))
        primeira = servidor.mensagens(f"p:{TEL}", desde=ultima, limite=1)
        self.assertEqual([m["id"] for m in primeira], ["l3"])
        segunda = servidor.mensagens(f"p:{TEL}", desde=primeira[0]["seq"], limite=1)
        self.assertEqual([m["id"] for m in segunda], ["t0"])

    def test_grupo_com_autor(self):
        msgs = servidor.mensagens(GRUPO)
        self.assertEqual([m["id"] for m in msgs], ["g1", "g2"])
        self.assertEqual(msgs[0]["autor"], "João Silva")
        self.assertIs(msgs[0]["autorSalvo"], True)
        self.assertEqual(msgs[0]["autorTelefone"], "+55 21 98888-7777")
        self.assertEqual(msgs[0]["autorId"], TEL)
        self.assertEqual(msgs[1]["autor"], "~ Maria")    # só nome de perfil
        self.assertIs(msgs[1]["autorSalvo"], False)
        self.assertEqual(msgs[1]["autorTelefone"], "+55 21 93333-2222")
        self.assertEqual(msgs[1]["autorId"], TEL_MARIA)


class TestBusca(Base):
    def test_acha_pelo_texto_com_a_conversa(self):
        res = servidor.busca("oi")
        self.assertEqual([m["id"] for m in res], ["l1", "t1"])  # mais nova primeiro
        for m in res:
            self.assertEqual(m["chave"], f"p:{TEL}")
            self.assertEqual(m["conversa"], "João Silva")

    def test_no_grupo(self):
        res = servidor.busca("café")
        self.assertEqual(len(res), 1)
        self.assertEqual(res[0]["chave"], GRUPO)
        self.assertEqual(res[0]["conversa"], "Família Silva")
        self.assertEqual(res[0]["autor"], "~ Maria")
        self.assertIsNone(res[0]["conversaSalva"])

    def test_sem_resultado(self):
        self.assertEqual(servidor.busca("xyzxyz"), [])

    def test_fora_status_canal_e_robo(self):
        self.gravar(("n1", "120363999@newsletter", "x", "status do canal", "2026-11-28 10:00:00-03:00", 0, None, None),
                    ("b1", "5511000@bot", "x", "status do robô", "2026-11-28 10:00:00-03:00", 0, None, None),
                    ("a8", JID_ANA, TEL_ANA, "meu status", "2026-11-28 10:00:00-03:00", 0, None, None))
        self.assertEqual([m["id"] for m in servidor.busca("status")], ["a8"])  # status1 é do @broadcast

    def test_conversa_de_lid_sem_telefone(self):
        self.gravar(("o1", "999888777@lid", "999888777@lid", "procura aqui", "2026-11-28 10:00:00-03:00", 0, None, None),
                    chats=[("999888777@lid", None, "2026-11-28 10:00:00-03:00")])
        self.assertEqual(servidor.busca("procura")[0]["conversa"], "Número oculto")


class TestTextoInvalido(Base):
    """Byte UTF-8 inválido (cliente modificado) no texto ou no nome não derruba a leitura."""
    JID = "5521977776666@s.whatsapp.net"

    def setUp(self):
        super().setUp()
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.execute("INSERT INTO chats VALUES (?, CAST(X'61FF62' AS TEXT), '2026-11-30 10:00:00-03:00')", [self.JID])
            c.execute(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES "
                "('ruim', ?, '5521977776666', CAST(X'61FF62' AS TEXT) || ' quebrado', '2026-11-30 10:00:00-03:00', 0)",
                [self.JID])
            c.execute(   # e no grupo, como a última mensagem
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES "
                "('ruim2', ?, '5521977776666', CAST(X'61FF62' AS TEXT), '2026-11-30 11:00:00-03:00', 0)", [GRUPO])
        c.close()
        with sqlite3.connect(wa.CONTACTS_DB_PATH) as c:
            c.execute("INSERT INTO whatsmeow_contacts (our_jid, their_jid, push_name) "
                      "VALUES ('eu', '5521966665555@s.whatsapp.net', CAST(X'61FF62' AS TEXT))")
        c.close()

    def test_funcoes(self):
        item = next(i for i in servidor.conversas("") if i["chave"] == "p:5521977776666")
        self.assertEqual((item["nome"], item["texto"]), ("~ a�b", "a�b quebrado"))
        self.assertEqual(next(i for i in servidor.conversas("") if i["chave"] == GRUPO)["texto"], "a�b")
        self.assertEqual([m["texto"] for m in servidor.mensagens("p:5521977776666")], ["a�b quebrado"])
        self.assertEqual([(m["id"], m["conversa"]) for m in servidor.busca("quebrado")], [("ruim", "~ a�b")])

    def test_http_200(self):
        tela = servidor.ServidorDaTela(("127.0.0.1", 0), servidor.Tela)
        threading.Thread(target=tela.serve_forever, daemon=True).start()
        self.addCleanup(tela.server_close)
        self.addCleanup(tela.shutdown)
        for caminho in ("/api/conversas", "/api/mensagens?chave=p:5521977776666",
                        f"/api/mensagens?chave={GRUPO}", "/api/busca?q=quebrado"):
            con = http.client.HTTPConnection("127.0.0.1", tela.server_address[1], timeout=10)
            try:
                con.request("GET", caminho, headers={"Host": HOST_BOM, "X-MeuWhats": "1"})
                resp = con.getresponse()
                corpo = resp.read()
            finally:
                con.close()
            self.assertEqual(resp.status, 200, caminho)
            self.assertIn("a�b", corpo.decode("utf-8"), caminho)

    def test_agenda_com_nome_invalido_e_mcp(self):
        agenda = wa.get_agenda()
        self.assertEqual(agenda.names["5521966665555"], "a�b")
        self.assertGreater(wa._agenda_cache["at"], 0.0)   # leu inteira e guardou
        self.assertEqual(agenda.lid_to_pn[LID], TEL)
        with contextlib.redirect_stderr(io.StringIO()) as erros:
            texto = wa.list_messages(chat_jid=self.JID, include_context=False)   # já vem formatado
            chats = wa.list_chats(query="5521977776666")
        self.assertIn("a�b quebrado", texto)
        self.assertEqual([c.jid for c in chats], [self.JID])
        self.assertEqual(erros.getvalue(), "")


class TestDestino(Base):
    def test_escolhe_a_forma_mais_recente(self):
        self.assertEqual(servidor.destino_da_chave(f"p:{TEL}"), JID_LID)
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.execute("INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) "
                      "VALUES ('t9', ?, ?, 'x', '2026-11-28 08:00:00-03:00', 1)", [JID_TEL, TEL])
        c.close()
        self.assertEqual(servidor.destino_da_chave(f"p:{TEL}"), JID_TEL)

    def test_grupo_e_pessoa_sem_mensagem(self):
        self.assertEqual(servidor.destino_da_chave(GRUPO), GRUPO)
        self.assertEqual(servidor.destino_da_chave("p:5599900000000"), "5599900000000")


class TestEstado(Base):
    def _ponte_de_verdade(self):
        # setUp troca por um lambda; aqui vale a função real, contra a ponte falsa
        return PONTE_LIGADA_ORIGINAL()

    def test_ponte_conectada(self):
        PonteFalsa.respostas["/status"] = (200, {"conectado": True})
        self.assertTrue(self._ponte_de_verdade())

    def test_ponte_sem_internet(self):
        PonteFalsa.respostas["/status"] = (200, {"conectado": False})
        self.assertFalse(self._ponte_de_verdade())

    def test_conexao_cortada_uma_vez_nao_e_ponte_desligada(self):
        PonteFalsa.respostas["/status"] = (200, {"conectado": True})
        PonteFalsa.cortar = 1
        self.assertTrue(self._ponte_de_verdade())
        self.assertEqual([c for c, _ in PonteFalsa.chamadas].count("/status"), 2)

    def test_conexao_cortada_sempre_e_ponte_desligada(self):
        PonteFalsa.respostas["/status"] = (200, {"conectado": True})
        PonteFalsa.cortar = 5
        self.assertFalse(self._ponte_de_verdade())
        self.assertEqual([c for c, _ in PonteFalsa.chamadas].count("/status"), 2)

    def test_ponte_antiga_sem_status(self):
        PonteFalsa.respostas.pop("/status", None)  # a falsa responde 404
        self.assertTrue(self._ponte_de_verdade())

    def test_ponte_desligada(self):
        servidor.PONTE = "http://127.0.0.1:%d/api" % porta_livre()
        self.assertFalse(self._ponte_de_verdade())

    def test_estado(self):
        servidor.ponte_ligada = lambda: False
        e = servidor.estado()
        self.assertEqual(e, {"ponte": False, "ultima": "2026-11-29 08:00:00-03:00", "envio": "texto"})

    def test_envio_conf_igual_a_ponte(self):
        # modoDeEnvio da ponte: 1ª linha útil inteira, TrimSpace + minúscula; só "texto" ou "tudo".
        casos = {
            "texto\n": "texto",
            "  TUDO \r\n": "tudo",
            "# x\n\n\tTexto\t\nnenhum\n": "texto",
            "texto # só texto\n": "nenhum",        # a linha inteira conta, não a 1ª palavra
            "texto agora\n": "nenhum",
            "enviar\ntexto\n": "nenhum",            # só a 1ª linha útil vale
            "# x\rtexto\n": "nenhum",               # \r sozinho não quebra linha no Go
            " tudo　\n": "tudo",           # espaço unicode o Go também tira
            "\x1ctexto\n": "nenhum",                # \x1c não é espaço no Go
            "﻿texto\n": "nenhum",              # BOM o Go não tira
            "": "nenhum",
        }
        for conteudo, esperado in casos.items():
            with open(self.conf, "wb") as f:
                f.write(conteudo.encode("utf-8"))
            self.assertEqual(servidor.modo_de_envio(), esperado, repr(conteudo))

    def test_envio_conf_utf8_invalido_e_comentarios(self):
        # Byte inválido não derruba: vira U+FFFD e a linha conta como qualquer outra.
        casos = {
            b"\xff\xfe\ntexto\n": "nenhum",               # 1ª linha útil é lixo
            b"# coment\xe1rio em latin-1\ntudo\n": "tudo",  # comentário com byte inválido é pulado
            b"#\xff\n   # outro\r\n\n\tTEXTO\r\n": "texto",
            b"\xfftexto\n": "nenhum",
            b"texto\xff\n": "nenhum",
            b"#tudo\n#texto\n": "nenhum",                 # só comentários
            b"\n\n  \r\n# x\n": "nenhum",
        }
        for conteudo, esperado in casos.items():
            with open(self.conf, "wb") as f:
                f.write(conteudo)
            self.assertEqual(wa.modo_de_envio(self.conf), esperado, repr(conteudo))
            self.assertEqual(servidor.modo_de_envio(), esperado, repr(conteudo))

    def test_envio_conf_ilegivel_vale_nenhum(self):
        self.assertEqual(wa.modo_de_envio(os.path.join(self.raiz, "nao-existe.conf")), "nenhum")
        self.assertEqual(wa.modo_de_envio(self.raiz), "nenhum")   # pasta: OSError

    def test_servidor_mcp_usa_a_mesma_regra(self):
        # main.py lê o envio.conf pelo wa.modo_de_envio (sem tocar no envio.conf real).
        import importlib.util
        caminho = os.path.join(servidor.RAIZ, "whatsapp-mcp-server", "main.py")
        spec = importlib.util.spec_from_file_location("main_mcp_teste", caminho)
        modulo = importlib.util.module_from_spec(spec)
        with mock.patch.object(wa, "modo_de_envio", return_value="texto") as falso:
            spec.loader.exec_module(modulo)
        falso.assert_called_once()
        self.assertEqual(os.path.basename(falso.call_args[0][0]), "envio.conf")
        self.assertEqual(modulo.MODO_DE_ENVIO, "texto")


class TestAgenda(Base):
    def test_salvo_so_com_full_name(self):
        agenda = wa.get_agenda()
        self.assertEqual(agenda.saved, {TEL})                     # João tem full_name; Maria só push
        self.assertEqual(wa.get_contact_name_info(JID_TEL), ("João Silva", True))
        self.assertEqual(wa.get_contact_name_info(JID_LID), ("João Silva", True))   # pelo LID
        self.assertEqual(wa.get_contact_name_info(f"{LID_MARIA}@lid"), ("Maria", False))
        self.assertEqual(wa.get_contact_name_info("5521900000000"), (None, False))
        # o MCP continua com o nome de antes (salvo, senão perfil)
        self.assertEqual(wa.get_contact_name(f"{LID_MARIA}@lid"), "Maria")
        self.assertEqual(wa.get_contact_name(JID_TEL), "João Silva")

    def test_nome_salvo_no_lid_ganha_do_perfil_no_telefone(self):
        with sqlite3.connect(wa.CONTACTS_DB_PATH) as c:
            c.execute("INSERT INTO whatsmeow_contacts (our_jid, their_jid, full_name) VALUES ('eu', ?, 'Maria Souza')",
                      [f"{LID_MARIA}@lid"])
        c.close()
        self.assertEqual(wa.get_contact_name_info(f"{TEL_MARIA}@s.whatsapp.net"), ("Maria Souza", True))

    def test_erro_no_banco_mantem_a_agenda_boa_e_tenta_de_novo(self):
        boa = wa.get_agenda()
        self.assertEqual(boa.lid_to_pn[LID], TEL)
        wa._agenda_cache["at"] = 0.0                   # venceu os 30 s
        wa.CONTACTS_DB_PATH = os.path.join(self.raiz, "nao-existe.db")
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertIs(wa.get_agenda(), boa)        # não troca por uma agenda vazia
        self.assertEqual(wa._agenda_cache["at"], 0.0)  # e não marca a hora: tenta de novo na próxima
        wa.CONTACTS_DB_PATH = os.path.join(self.store, "whatsapp.db")
        nova = wa.get_agenda()
        self.assertIsNot(nova, boa)
        self.assertGreater(wa._agenda_cache["at"], 0.0)

    def test_erro_sem_agenda_anterior_nao_guarda(self):
        wa.CONTACTS_DB_PATH = os.path.join(self.raiz, "nao-existe.db")
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(wa.get_agenda().lid_to_pn, {})
        self.assertIsNone(wa._agenda_cache["agenda"])

    def test_trava_entre_threads(self):
        self.assertTrue(hasattr(wa._agenda_trava, "acquire"))
        resultados = []
        threads = [threading.Thread(target=lambda: resultados.append(wa.get_agenda())) for _ in range(8)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        self.assertEqual(len({id(a) for a in resultados}), 1)   # leu o banco uma vez só


# ---------------------------------------------------------------- envio

class TestEnviar(Base):
    def test_texto_vazio_400(self):
        status, r = servidor.enviar(f"p:{TEL}", "   ")
        self.assertEqual(status, 400)
        self.assertFalse(r["ok"])
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_envio_conf_nenhum_403(self):
        self.escrever_conf("nenhum")
        status, r = servidor.enviar(f"p:{TEL}", "olá")
        self.assertEqual(status, 403)
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_sem_envio_conf_vale_nenhum(self):
        os.remove(self.conf)
        self.assertEqual(servidor.enviar(f"p:{TEL}", "olá")[0], 403)

    def test_ponte_desligada_503(self):
        servidor.PONTE = f"http://127.0.0.1:{porta_livre()}/api"  # porta fechada, nunca a 8741
        status, r = servidor.enviar(f"p:{TEL}", "olá")
        self.assertEqual(status, 503)
        self.assertFalse(r["ok"])

    def test_ponte_aceita_200(self):
        PonteFalsa.respostas["/send"] = (200, {"success": True, "message": "enviado"})
        status, r = servidor.enviar(f"p:{TEL}", "  olá  ")
        self.assertEqual(status, 200)
        self.assertEqual(r, {"ok": True, "erro": None})
        self.assertEqual(PonteFalsa.chamadas, [("/send", {"recipient": JID_LID, "message": "olá"})])

    def test_ponte_recusa_502(self):
        PonteFalsa.respostas["/send"] = (200, {"success": False, "message": "envio bloqueado"})
        status, r = servidor.enviar(f"p:{TEL}", "olá")
        self.assertEqual(status, 502)
        self.assertEqual(r["erro"], "envio bloqueado")

    def test_ponte_erro_http_502(self):
        PonteFalsa.respostas["/send"] = (500, "pane geral")
        status, r = servidor.enviar(GRUPO, "olá")
        self.assertEqual(status, 502)
        self.assertEqual(r["erro"], "pane geral")

    def test_so_responde_pessoa_e_grupo(self):
        PonteFalsa.respostas["/send"] = (200, {"success": True})
        for chave in ("status@broadcast", "120363999@newsletter", "5511000@bot", "p:", "p:abc", "p:55 21",
                      "x@g.us", f"{GRUPO}.evil", f"p:{TEL}\n", "5521988887777@s.whatsapp.net", ""):
            status, r = servidor.enviar(chave, "olá")
            self.assertEqual((status, r["erro"]), (400, "Não dá para responder nesta conversa."), repr(chave))
        self.assertEqual(PonteFalsa.chamadas, [])
        self.assertEqual(servidor.enviar("120363-1234@g.us", "olá")[0], 200)

    def test_ponte_nao_responde_a_tempo_504_incerto(self):
        servidor.TEMPO_ENVIO = 0.3
        PonteFalsa.atraso = 1.5
        PonteFalsa.respostas["/send"] = (200, {"success": True})
        status, r = servidor.enviar(f"p:{TEL}", "olá")
        self.assertEqual(status, 504)
        self.assertEqual(r["ok"], False)
        self.assertTrue(r["incerto"])
        self.assertIn("confira na conversa", r["erro"])
        self.assertEqual(len(PonteFalsa.chamadas), 1)   # o pedido chegou à ponte: pode ter ido

    def test_erro_da_ponte_depois_de_enviar_504_incerto(self):
        # A ponte marca "incerto" quando o erro veio do SendMessage ou depois: a mensagem pode ter ido.
        casos = [
            (500, {"success": False, "incerto": True, "message": "Error sending message: websocket caiu"}),
            (500, {"success": False, "incerto": True, "message": "qualquer texto"}),
            (500, {"success": False, "message": "Error sending message: sem o campo (ponte antiga)"}),
            (200, {"success": False, "message": "Error sending message: context deadline exceeded"}),
        ]
        for status_ponte, resposta in casos:
            PonteFalsa.respostas["/send"] = (status_ponte, resposta)
            status, r = servidor.enviar(f"p:{TEL}", "olá")
            self.assertEqual((status, r), (504, {"ok": False, "incerto": True, "erro": servidor.ERRO_INCERTO}),
                             resposta)

    def test_erro_da_ponte_antes_de_enviar_502(self):
        # Antes do envio (desconectada, número inválido, upload): falha certa, o texto volta à caixa.
        casos = [
            (500, {"success": False, "message": "Not connected to WhatsApp"}, "Not connected to WhatsApp"),
            (500, {"success": False, "incerto": False, "message": "Error sending message: x"}, "Error sending message: x"),
            (500, {"success": False, "incerto": "true", "message": "recusado"}, "recusado"),
            (400, {"success": False, "message": "Error parsing JID: x"}, "Error parsing JID: x"),
            (500, "Error sending message: texto puro, não JSON", "Error sending message: texto puro, não JSON"),
        ]
        for status_ponte, resposta, erro in casos:
            PonteFalsa.respostas["/send"] = (status_ponte, resposta)
            status, r = servidor.enviar(f"p:{TEL}", "olá")
            self.assertEqual((status, r), (502, {"ok": False, "erro": erro}), resposta)

    def test_ponte_cai_no_meio_504(self):
        with mock.patch.object(servidor.urllib.request, "urlopen", side_effect=ConnectionResetError()):
            self.assertEqual(servidor.enviar(f"p:{TEL}", "olá")[0], 504)
        with mock.patch.object(servidor.urllib.request, "urlopen",
                               side_effect=servidor.urllib.error.URLError(ConnectionRefusedError())):
            self.assertEqual(servidor.enviar(f"p:{TEL}", "olá")[0], 503)


# ---------------------------------------------------------------- mídia

class TestMidia(Base):
    def pasta_do_chat(self, chat):
        pasta = os.path.join(self.store, chat.replace(":", "_"))
        os.makedirs(pasta, exist_ok=True)
        return pasta

    def test_arquivo_local_sem_chamar_a_ponte(self):
        caminho = os.path.join(self.pasta_do_chat(JID_LID), no_disco("l2", "foto.jpg"))
        with open(caminho, "wb") as f:
            f.write(b"\xff\xd8jpeg")
        real, erro = servidor.arquivo_da_midia(JID_LID, "l2")
        self.assertIsNone(erro)
        self.assertEqual(real, os.path.realpath(caminho))
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_mensagem_sem_midia(self):
        self.assertEqual(servidor.arquivo_da_midia(JID_LID, "l1"), (None, "Mensagem sem mídia."))
        self.assertEqual(servidor.arquivo_da_midia(JID_LID, "nao-existe")[0], None)

    def test_nome_com_volta_de_pasta_fica_so_o_final(self):
        # filename "..\..\..\..\segredo.txt": como na ponte, sobra "segredo.txt", dentro da pasta da conversa.
        pasta = self.pasta_do_chat(JID_ANA)
        segredo = os.path.join(self.raiz, "segredo.txt")
        with open(segredo, "w") as f:
            f.write("não pode sair")
        # Ponte (falsa) devolvendo o arquivo de fora: o _na_pasta recusa.
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": segredo})
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a2"), (None, "Arquivo fora da pasta da ponte."))
        self.assertEqual(len(PonteFalsa.chamadas), 1)
        # O que a ponte de verdade salva fica na pasta e abre direto.
        PonteFalsa.chamadas.clear()
        dentro = os.path.join(pasta, no_disco("a2", "segredo.txt"))
        with open(dentro, "w") as f:
            f.write("ok")
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a2"), (os.path.realpath(dentro), None))
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_nome_limpo_igual_a_ponte(self):
        # Esperado = nomeDeArquivoSeguro do main.go (Go no Windows).
        casos = {
            "foto.jpg": "foto.jpg",
            "a...pdf": "a...pdf",
            "Proposta final...pdf": "Proposta final...pdf",
            "x..jpg": "x..jpg",
            "Ata 10:30.pdf": "Ata 1030.pdf",
            "../x.jpg": "x.jpg",
            "a/b.jpg": "b.jpg",
            "a\\b.jpg": "b.jpg",
            "pasta/": "pasta",
            "C:x.jpg": "x.jpg",                     # volume do Windows sai
            "C:\\Users\\x\\nota.pdf": "nota.pdf",
            "//host/share/doc.pdf": "doc.pdf",
            "\\\\?\\C:\\a\\b.pdf": "b.pdf",
            "a\x00.jpg": "a.jpg", "a\n.jpg": "a.jpg", "a\x7f.jpg": "a.jpg", "a\x85.jpg": "a.jpg",
            'a<b>c"d|e?f*.txt': "abcdef.txt",
            "  relatório final.pdf\u3000": "relatório final.pdf",
            "\u200eLRM.pdf": "LRM.pdf",             # formato (Cf) sai, como na ponte
            "boleto\u202efdp.exe": "boletofdp.exe",  # RLO: não disfarça mais a extensão
            "a\u2066b\u2069\u200b\ufeff\u00ad.pdf": "ab.pdf",
            "ç:x.pdf": "çx.pdf",                    # 1º caractere de 2 bytes: não é volume
        }
        for nome, esperado in casos.items():
            self.assertEqual(servidor.nome_de_arquivo_seguro(nome), esperado, repr(nome))
        for ruim in ("", ".", "..", "../", "a/..", "a/.", " .. ", "/", "\\", "C:", "x:", ":", "\x00", "\x85",
                     "//host/share", "//host/share/", "\\\\.\\C:", "  ", "a/  ", "<>", "\u202e", " \u200e ", None):
            self.assertIsNone(servidor.nome_de_arquivo_seguro(ruim), repr(ruim))

    def test_componente_igual_a_ponte(self):
        casos = {"3EB0ABC": "3EB0ABC", "a:1@s.whatsapp.net": "a_1@s.whatsapp.net", "a/b\\c": "a_b_c",
                 "id ✓": "id__", "...": "...", "..x": "..x", "a\x00": "a_", "😀": "_"}
        for s, esperado in casos.items():
            self.assertEqual(servidor.componente_seguro(s), esperado, repr(s))
        for ruim in ("", ".", ".."):
            self.assertIsNone(servidor.componente_seguro(ruim), repr(ruim))

    def test_nomes_que_a_ponte_aceita_abrem_do_disco(self):
        pasta = self.pasta_do_chat(JID_ANA)
        casos = [   # (id, filename no banco, arquivo que a ponte salvou)
            ("n1", "a...pdf", no_disco("n1", "a...pdf")),
            ("n2", "Ata 10:30.pdf", no_disco("n2", "Ata 1030.pdf")),
            ("n3", "antigo/pasta/nota.pdf", no_disco("n3", "nota.pdf")),
            ("3EB0:AB/C\\D", "voz.ogg", no_disco("3EB0:AB/C\\D", "voz.ogg")),
            ("id ✓", "foto.jpg", no_disco("id ✓", "foto.jpg")),
            ("..x", "foto.jpg", no_disco("..x", "foto.jpg")),
            ("..", "foto.jpg", no_disco("..", "foto.jpg")),   # id qualquer: o hash nunca é . ou ..
            (".", "foto.jpg", no_disco(".", "foto.jpg")),
        ]
        for mid, nome, arquivo in casos:
            self.gravar((mid, JID_ANA, TEL_ANA, "", "2026-11-01 09:00:00-03:00", 0, "document", nome))
            caminho = os.path.join(pasta, arquivo)
            with open(caminho, "wb") as f:
                f.write(b"x")
            self.assertEqual(servidor.arquivo_da_midia(JID_ANA, mid), (os.path.realpath(caminho), None), mid)
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_limpeza_que_falha_vai_direto_a_ponte(self):
        pasta = self.pasta_do_chat(JID_ANA)
        casos = [("v1", ".."), ("v2", ""), ("v3", "a/.."), ("v4", "C:"), ("v5", "\u202e")]
        for mid, nome in casos:
            self.gravar((mid, JID_ANA, TEL_ANA, "", "2026-11-01 09:00:00-03:00", 0, "image", nome))
        destino = os.path.join(pasta, "salvo.jpg")
        with open(destino, "wb") as f:
            f.write(b"x")
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": destino})
        for mid, nome in casos:
            PonteFalsa.chamadas.clear()
            caminho, _, para_baixar, erro = servidor.localizar_midia(JID_ANA, mid)
            self.assertEqual((caminho, erro), (os.path.realpath(destino), None), (mid, nome))
            self.assertIsNone(para_baixar, (mid, nome))   # Content-Disposition cai em "arquivo"
            self.assertEqual(PonteFalsa.chamadas, [("/download", {"message_id": mid, "chat_jid": JID_ANA})])

    def test_nome_no_disco_igual_a_ponte(self):
        # Vetor fixo: o mesmo que o downloadMedia do main.go gera.
        self.assertEqual(servidor.nome_no_disco("3EB0ABC", "boleto.pdf"), "573b7dd4cfb73c749d9b6aa6_boleto.pdf")
        self.assertEqual(servidor.prefixo_do_id("3eb0abc"), "920cc9d0ff2d68a12714b972")
        for mid in ("3EB0ABC", "id ✓", "a_b", "..", "x" * 300):
            self.assertEqual(servidor.nome_no_disco(mid, "a.pdf"), no_disco(mid, "a.pdf"), mid)

    def test_ids_que_so_mudam_na_caixa_nao_dividem_o_arquivo(self):
        # NTFS não diferencia caixa: com o id cru no nome, 3eb0abc abriria o arquivo de 3EB0ABC.
        pasta = self.pasta_do_chat(GRUPO)
        for mid in ("3EB0ABC", "3eb0abc", "3EB0ABC!x", "3EB0ABC_x"):
            self.gravar((mid, GRUPO, TEL, "", "2026-11-25 10:00:00-03:00", 0, "document", "boleto.pdf"))
        legitimo = os.path.join(pasta, no_disco("3EB0ABC", "boleto.pdf"))
        with open(legitimo, "wb") as f:
            f.write(b"%PDF legitimo")
        self.assertEqual(servidor.arquivo_da_midia(GRUPO, "3EB0ABC"), (os.path.realpath(legitimo), None))
        self.assertEqual(PonteFalsa.chamadas, [])
        PonteFalsa.respostas["/download"] = (200, {"success": False, "message": "expirou"})
        for outro in ("3eb0abc", "3EB0ABC!x", "3EB0ABC_x"):
            PonteFalsa.chamadas.clear()
            real, erro = servidor.arquivo_da_midia(GRUPO, outro)
            self.assertIsNone(real, outro)   # não pega o arquivo do outro: vai à ponte
            self.assertEqual(PonteFalsa.chamadas, [("/download", {"message_id": outro, "chat_jid": GRUPO})])

    def test_jid_da_conversa_fora_do_padrao_recusado(self):
        for chat in ("../store@lid", "a:1@s.whatsapp.net", "status@broadcast", "x@newsletter", "",
                     "123@lid/../..", "123@g.us\n", "1 2@lid"):
            real, erro = servidor.arquivo_da_midia(chat, "a3")
            self.assertIsNone(real, repr(chat))
            self.assertEqual(erro, "Conversa ou mensagem inválida.")
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "")[1], "Conversa ou mensagem inválida.")
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "..\\a3")[1], "Mensagem sem mídia.")   # não está no banco
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_ponte_devolve_subpasta_ou_pasta_de_outra_conversa(self):
        sub = os.path.join(self.pasta_do_chat(JID_ANA), "sub")
        os.makedirs(sub)
        outra = self.pasta_do_chat(JID_TEL)
        for pasta in (sub, outra, self.store):
            arquivo = os.path.join(pasta, no_disco("a3", "voz.ogg"))
            with open(arquivo, "wb") as f:
                f.write(b"OggS")
            PonteFalsa.respostas["/download"] = (200, {"success": True, "path": arquivo})
            self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a3"), (None, "Arquivo fora da pasta da ponte."), pasta)

    def test_ponte_devolve_path_que_nao_e_texto(self):
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": ["x"]})
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a3")[1], "Arquivo fora da pasta da ponte.")

    def test_ponte_nao_responde_a_tempo(self):
        with mock.patch.object(servidor.urllib.request, "urlopen", side_effect=TimeoutError()):
            self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a3"),
                             (None, "A ponte não respondeu a tempo; tente de novo."))

    def test_disposicao(self):
        d = servidor.disposicao('relatório "final"\\\r\nX.pdf')
        self.assertEqual(d, "attachment; filename=\"relatrio finalX.pdf\"; "
                            "filename*=UTF-8''relat%C3%B3rio%20%22final%22%5C%0D%0AX.pdf")
        self.assertNotIn("\r", d)
        self.assertNotIn("\n", d)
        self.assertEqual(servidor.disposicao("ção.pdf").split(";")[1].strip(), 'filename="o.pdf"')
        self.assertIn('filename="arquivo"', servidor.disposicao("çã"))
        self.assertIn('filename="arquivo"', servidor.disposicao(""))

    def test_ponte_baixa_dentro_da_pasta(self):
        destino = os.path.join(self.pasta_do_chat(JID_ANA), no_disco("a3", "voz.ogg"))

        def baixar():
            with open(destino, "wb") as f:
                f.write(b"OggS")
        PonteFalsa.ao_baixar = baixar
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": destino})
        real, erro = servidor.arquivo_da_midia(JID_ANA, "a3")
        self.assertIsNone(erro)
        self.assertEqual(real, os.path.realpath(destino))
        self.assertEqual(PonteFalsa.chamadas, [("/download", {"message_id": "a3", "chat_jid": JID_ANA})])
        # da segunda vez já está na pasta: sem chamar a ponte
        PonteFalsa.chamadas.clear()
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a3"), (os.path.realpath(destino), None))
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_ponte_diz_que_baixou_mas_nao_ha_arquivo(self):
        destino = os.path.join(self.pasta_do_chat(JID_ANA), no_disco("a3", "voz.ogg"))
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": destino})
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a3"), (None, "Arquivo fora da pasta da ponte."))

    def test_ponte_devolve_caminho_fora_da_pasta(self):
        fora = os.path.join(self.raiz, "fora.ogg")
        with open(fora, "wb") as f:
            f.write(b"OggS")
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": fora})
        real, erro = servidor.arquivo_da_midia(JID_ANA, "a3")
        self.assertIsNone(real)
        self.assertEqual(erro, "Arquivo fora da pasta da ponte.")

    def test_ponte_devolve_pasta_vizinha_com_mesmo_prefixo(self):
        vizinha = self.store + "2"
        os.makedirs(vizinha)
        arquivo = os.path.join(vizinha, no_disco("a3", "voz.ogg"))
        with open(arquivo, "wb") as f:
            f.write(b"OggS")
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": arquivo})
        self.assertEqual(servidor.arquivo_da_midia(JID_ANA, "a3")[1], "Arquivo fora da pasta da ponte.")

    def test_ponte_nao_entrega(self):
        PonteFalsa.respostas["/download"] = (200, {"success": False, "message": "expirou"})
        real, erro = servidor.arquivo_da_midia(JID_ANA, "a3")
        self.assertIsNone(real)
        self.assertIn("não entregou", erro)

    def test_ponte_desligada(self):
        servidor.PONTE = f"http://127.0.0.1:{porta_livre()}/api"
        real, erro = servidor.arquivo_da_midia(JID_ANA, "a3")
        self.assertIsNone(real)
        self.assertIn("desligada", erro)


# ---------------------------------------------------------------- HTTP

class TestHttp(Base):
    def setUp(self):
        super().setUp()
        self.http = ThreadingHTTPServer(("127.0.0.1", 0), servidor.Tela)
        self.porta = self.http.server_address[1]
        threading.Thread(target=self.http.serve_forever, daemon=True).start()
        self.addCleanup(self.http.server_close)
        self.addCleanup(self.http.shutdown)

    def pedir(self, metodo, caminho, corpo=None, cabecalhos=None):
        """GET leva o X-MeuWhats como a tela; valor None tira o cabeçalho."""
        con = http.client.HTTPConnection("127.0.0.1", self.porta, timeout=10)
        try:
            h = {"Host": HOST_BOM}
            if metodo == "GET":
                h["X-MeuWhats"] = "1"
            h.update(cabecalhos or {})
            h = {k: v for k, v in h.items() if v is not None}
            dado = None if corpo is None else (corpo if isinstance(corpo, bytes) else json.dumps(corpo).encode())
            if dado is not None:
                h.setdefault("Content-Type", "application/json")
            con.request(metodo, caminho, body=dado, headers=h)
            resp = con.getresponse()
            return resp.status, dict(resp.getheaders()), resp.read()
        finally:
            con.close()

    def post_enviar(self, corpo, **extra):
        h = {"X-MeuWhats": "1", "Origin": f"http://{HOST_BOM}"}
        h.update(extra)
        return self.pedir("POST", "/api/enviar", corpo, h)

    def test_host_errado_403(self):
        status, _, corpo = self.pedir("GET", "/api/conversas", cabecalhos={"Host": "evil.example:8742"})
        self.assertEqual(status, 403)
        status, _, _ = self.pedir("GET", "/api/conversas", cabecalhos={"Host": f"127.0.0.1:{self.porta}"})
        self.assertEqual(status, 403)
        status, _, _ = self.post_enviar({"chave": GRUPO, "texto": "x"}, Host="evil.example")
        self.assertEqual(status, 403)

    def test_get_conversas_ok(self):
        status, h, corpo = self.pedir("GET", "/api/conversas?q=jo%C3%A3o")
        self.assertEqual(status, 200)
        self.assertEqual(h["Cache-Control"], "no-store")
        self.assertEqual([i["chave"] for i in json.loads(corpo)], [f"p:{TEL}"])

    def test_get_mensagens_e_limite_invalido(self):
        status, _, corpo = self.pedir("GET", f"/api/mensagens?chave=p:{TEL}&limite=2")
        self.assertEqual(status, 200)
        self.assertEqual([m["id"] for m in json.loads(corpo)], ["l1", "l2"])
        status, _, _ = self.pedir("GET", f"/api/mensagens?chave=p:{TEL}&limite=abc")
        self.assertEqual(status, 400)

    def test_get_busca_curta_vazia(self):
        status, _, corpo = self.pedir("GET", "/api/busca?q=o")
        self.assertEqual((status, json.loads(corpo)), (200, []))

    def test_get_midia(self):
        pasta = os.path.join(self.store, JID_LID)
        os.makedirs(pasta)
        with open(os.path.join(pasta, no_disco("l2", "foto.jpg")), "wb") as f:
            f.write(b"\xff\xd8jpeg")
        status, h, corpo = self.pedir("GET", f"/api/midia?chat={JID_LID}&id=l2")
        self.assertEqual(status, 200)
        self.assertEqual(corpo, b"\xff\xd8jpeg")
        self.assertEqual(h["Content-Type"], "image/jpeg")
        self.assertEqual(h["X-Content-Type-Options"], "nosniff")
        self.assertEqual(h["Content-Security-Policy"], "default-src 'none'; sandbox")
        self.assertEqual(h["X-Frame-Options"], "DENY")
        self.assertEqual(h["Cross-Origin-Resource-Policy"], "same-origin")
        self.assertEqual(h["Cross-Origin-Opener-Policy"], "same-origin")
        self.assertIn("X-MeuWhats", h["Vary"])
        self.assertNotIn("Content-Disposition", h)
        status, h, _ = self.pedir("GET", f"/api/midia?chat={JID_LID}&id=l1")
        self.assertEqual(status, 404)
        self.assertEqual(h["Content-Security-Policy"], "default-src 'none'; sandbox")
        self.assertEqual(h["X-Content-Type-Options"], "nosniff")

    def midia(self, mid, chat, media_type, nome, conteudo):
        self.gravar((mid, chat, "x", "", "2026-11-28 10:00:00-03:00", 0, media_type, nome))
        pasta = os.path.join(self.store, chat)
        os.makedirs(pasta, exist_ok=True)
        with open(os.path.join(pasta, no_disco(mid, nome)), "wb") as f:
            f.write(conteudo)
        return self.pedir("GET", f"/api/midia?chat={chat}&id={mid}")

    def test_midia_fora_da_lista_vira_download(self):
        svg = b'<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>'
        casos = [
            ("m1", "image", "x.svg", svg),
            ("m2", "image", "x.html", b"<script>alert(1)</script>"),
            ("m3", "document", "foto.jpg", b"\xff\xd8"),     # documento nunca abre na tela
            ("m4", "document", "nota.pdf", b"%PDF"),
            ("m5", "video", "filme.mkv", b"x"),
            ("m6", "image", "semextensao", b"x"),
        ]
        for mid, tipo, nome, conteudo in casos:
            status, h, corpo = self.midia(mid, JID_ANA, tipo, nome, conteudo)
            self.assertEqual(status, 200, nome)
            self.assertEqual(h["Content-Type"], "application/octet-stream", nome)
            self.assertTrue(h["Content-Disposition"].startswith("attachment;"), nome)
            self.assertEqual(h["Content-Security-Policy"], "default-src 'none'; sandbox")
            self.assertEqual(h["X-Content-Type-Options"], "nosniff")
            self.assertEqual(corpo, conteudo)

    def test_midia_da_lista_abre_na_tela(self):
        casos = {"a.jpeg": "image/jpeg", "a.PNG": "image/png", "a.gif": "image/gif", "a.webp": "image/webp",
                 "a.ogg": "audio/ogg", "a.mp3": "audio/mpeg", "a.m4a": "audio/mp4", "a.aac": "audio/aac",
                 "a.mp4": "video/mp4", "a.3gp": "video/3gpp", "a.webm": "video/webm"}
        for i, (nome, tipo) in enumerate(casos.items()):
            status, h, _ = self.midia(f"k{i}", JID_ANA, "image", nome, b"x")
            self.assertEqual((status, h["Content-Type"]), (200, tipo), nome)
            self.assertNotIn("Content-Disposition", h)

    def test_midia_nome_com_acento_no_download(self):
        status, h, _ = self.midia("d1", JID_ANA, "document", "relatório final.pdf", b"%PDF")
        self.assertEqual(status, 200)
        self.assertEqual(h["Content-Disposition"],
                         "attachment; filename=\"relatrio final.pdf\"; filename*=UTF-8''relat%C3%B3rio%20final.pdf")

    def test_nome_do_download_vem_do_banco_limpo(self):
        # Não corta o caminho no "_": id com "_" e nome antigo com ":" saem certos.
        pasta = os.path.join(self.store, JID_ANA)
        os.makedirs(pasta, exist_ok=True)
        casos = [("x_1", "Ata 10:30.pdf", no_disco("x_1", "Ata 1030.pdf"), "Ata 1030.pdf"),
                 ("x2", "Proposta final...pdf", no_disco("x2", "Proposta final...pdf"), "Proposta final...pdf"),
                 ("x3", "velho/a_b.pdf", no_disco("x3", "a_b.pdf"), "a_b.pdf")]
        for mid, nome, arquivo, baixa in casos:
            self.gravar((mid, JID_ANA, "x", "", "2026-11-28 10:00:00-03:00", 0, "document", nome))
            with open(os.path.join(pasta, arquivo), "wb") as f:
                f.write(b"%PDF")
            status, h, corpo = self.pedir("GET", f"/api/midia?chat={JID_ANA}&id={mid}")
            self.assertEqual((status, corpo), (200, b"%PDF"), nome)
            self.assertEqual(h["Content-Disposition"], servidor.disposicao(baixa), nome)
            self.assertIn(f'filename="{baixa}"', h["Content-Disposition"])
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_get_caminho_desconhecido_404(self):
        self.assertEqual(self.pedir("GET", "/api/nada")[0], 404)

    def test_get_api_sem_cabecalho_da_tela_403(self):
        for caminho in ("/api/estado", "/api/conversas", f"/api/mensagens?chave=p:{TEL}", "/api/busca?q=oi",
                        f"/api/midia?chat={JID_LID}&id=l2", "/api/nada"):
            status, h, corpo = self.pedir("GET", caminho, cabecalhos={"X-MeuWhats": None})
            self.assertEqual(status, 403, caminho)
            self.assertEqual(h["X-Frame-Options"], "DENY")
            status, _, _ = self.pedir("GET", caminho, cabecalhos={"X-MeuWhats": "0"})
            self.assertEqual(status, 403, caminho)
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_get_api_vinda_de_fora_ou_navegacao_403(self):
        for extra in ({"Sec-Fetch-Site": "cross-site"}, {"Sec-Fetch-Site": "same-site"}, {"Sec-Fetch-Site": "none"},
                      {"Sec-Fetch-Dest": "document"}, {"Sec-Fetch-Dest": "iframe"}, {"Sec-Fetch-Dest": "frame"},
                      {"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Dest": "document"}):
            self.assertEqual(self.pedir("GET", "/api/conversas", cabecalhos=extra)[0], 403, extra)
        ok = {"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Dest": "empty"}
        self.assertEqual(self.pedir("GET", "/api/conversas", cabecalhos=ok)[0], 200)

    def test_get_mensagens_desde_e_antes_id(self):
        status, _, corpo = self.pedir("GET", f"/api/mensagens?chave=p:{TEL}&desde=2")
        self.assertEqual((status, [m["id"] for m in json.loads(corpo)]), (200, ["l1", "l2"]))
        self.assertEqual(self.pedir("GET", f"/api/mensagens?chave=p:{TEL}&desde=abc")[0], 400)
        status, _, corpo = self.pedir(
            "GET", f"/api/mensagens?chave=p:{TEL}&antes=2026-11-26%2021:00:00-03:00&antesId=l1")
        self.assertEqual([m["id"] for m in json.loads(corpo)], ["t1", "t2"])
        # "depois" saiu: é ignorado e vem a página mais nova
        status, _, corpo = self.pedir("GET", f"/api/mensagens?chave=p:{TEL}&depois=2026-11-26&limite=1")
        self.assertEqual([m["id"] for m in json.loads(corpo)], ["l2"])

    def test_falha_depois_do_cabecalho_nao_manda_outra_resposta(self):
        pasta = os.path.join(self.store, JID_LID)
        os.makedirs(pasta)
        with open(os.path.join(pasta, no_disco("l2", "foto.jpg")), "wb") as f:
            f.write(b"\xff\xd8jpeg")

        def quebra(handler, f):
            handler.wfile.write(b"\xff")
            raise OSError("disco sumiu")
        with mock.patch.object(servidor.Tela, "_enviar_arquivo", quebra):
            with socket.create_connection(("127.0.0.1", self.porta), timeout=10) as s:
                s.sendall(f"GET /api/midia?chat={JID_LID}&id=l2 HTTP/1.1\r\nHost: {HOST_BOM}\r\n"
                          "X-MeuWhats: 1\r\nConnection: close\r\n\r\n".encode())
                bruto = b""
                while bloco := s.recv(65536):
                    bruto += bloco
        self.assertTrue(bruto.startswith(b"HTTP/1.0 200"), bruto[:40])
        self.assertEqual(bruto.count(b"HTTP/1.0 "), 1)   # nenhum 500 grudado depois
        self.assertNotIn(b"Falha ao ler", bruto)

    def test_cliente_desiste_no_meio(self):
        def desiste(handler, f):
            raise ConnectionAbortedError()
        pasta = os.path.join(self.store, JID_LID)
        os.makedirs(pasta)
        with open(os.path.join(pasta, no_disco("l2", "foto.jpg")), "wb") as f:
            f.write(b"\xff\xd8jpeg")
        with mock.patch.object(servidor.Tela, "_enviar_arquivo", desiste):
            with socket.create_connection(("127.0.0.1", self.porta), timeout=10) as s:
                s.sendall(f"GET /api/midia?chat={JID_LID}&id=l2 HTTP/1.1\r\nHost: {HOST_BOM}\r\n"
                          "X-MeuWhats: 1\r\n\r\n".encode())
                bruto = b""
                while bloco := s.recv(65536):
                    bruto += bloco
        self.assertEqual(bruto.count(b"HTTP/1.0 "), 1)
        # o servidor segue de pé
        self.assertEqual(self.pedir("GET", "/api/estado")[0], 200)

    def test_post_banco_quebrado_500_json(self):
        with open(servidor.MENSAGENS_DB, "wb") as f:
            f.write(b"isto nao e um banco sqlite" * 100)
        status, h, corpo = self.post_enviar({"chave": GRUPO, "texto": "olá"})
        self.assertEqual(status, 500)
        self.assertEqual(h["Content-Type"], "application/json; charset=utf-8")
        self.assertFalse(json.loads(corpo)["ok"])
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_post_conversa_que_nao_responde_400(self):
        status, _, corpo = self.post_enviar({"chave": "status@broadcast", "texto": "olá"})
        self.assertEqual((status, json.loads(corpo)["erro"]), (400, "Não dá para responder nesta conversa."))

    def test_post_ponte_lenta_504(self):
        servidor.TEMPO_ENVIO = 0.3
        PonteFalsa.atraso = 1.5
        status, _, corpo = self.post_enviar({"chave": GRUPO, "texto": "olá"})
        self.assertEqual(status, 504)
        self.assertTrue(json.loads(corpo)["incerto"])

    def test_x_frame_options_em_toda_resposta(self):
        for metodo, caminho, corpo, extra in (("GET", "/api/estado", None, None), ("GET", "/api/nada", None, None),
                                              ("GET", "/api/estado", None, {"Host": "evil.example"}),
                                              ("POST", "/api/enviar", {}, None)):
            _, h, _ = self.pedir(metodo, caminho, corpo, extra)
            self.assertEqual(h["X-Frame-Options"], "DENY", caminho)
            self.assertEqual(h["X-Content-Type-Options"], "nosniff", caminho)
            self.assertEqual(h["Cross-Origin-Opener-Policy"], "same-origin", caminho)
            self.assertEqual(h["Cross-Origin-Resource-Policy"], "same-origin", caminho)

    def test_post_sem_cabecalho_403(self):
        status, _, corpo = self.pedir("POST", "/api/enviar", {"chave": GRUPO, "texto": "x"},
                                      {"Origin": f"http://{HOST_BOM}"})
        self.assertEqual(status, 403)
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_post_origem_de_fora_403(self):
        for origem in ("https://evil.example", "null", f"http://{HOST_BOM}.evil.example"):
            status, _, _ = self.post_enviar({"chave": GRUPO, "texto": "x"}, Origin=origem)
            self.assertEqual(status, 403, origem)
        self.assertEqual(PonteFalsa.chamadas, [])

    def test_post_valido_envia(self):
        PonteFalsa.respostas["/send"] = (200, {"success": True})
        status, _, corpo = self.post_enviar({"chave": f"p:{TEL}", "texto": "olá"})
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(corpo), {"ok": True, "erro": None})
        self.assertEqual(PonteFalsa.chamadas, [("/send", {"recipient": JID_LID, "message": "olá"})])

    def test_post_valido_sem_origin(self):
        PonteFalsa.respostas["/send"] = (200, {"success": True})
        h = {"X-MeuWhats": "1"}
        status, _, _ = self.pedir("POST", "/api/enviar", {"chave": GRUPO, "texto": "olá"}, h)
        self.assertEqual(status, 200)

    def test_post_caminho_errado_404(self):
        status, _, _ = self.pedir("POST", "/api/outro", {}, {"X-MeuWhats": "1"})
        self.assertEqual(status, 404)

    def test_post_json_invalido_400(self):
        self.assertEqual(self.post_enviar(b"{nao e json")[0], 400)

    def test_post_json_que_nao_e_objeto_400(self):
        self.assertEqual(self.post_enviar(b"[1, 2]")[0], 400)
        self.assertEqual(self.post_enviar(b'"texto"')[0], 400)

    def test_post_envio_desligado_403(self):
        self.escrever_conf("nenhum")
        status, _, corpo = self.post_enviar({"chave": GRUPO, "texto": "olá"})
        self.assertEqual(status, 403)
        self.assertIn("envio.conf", json.loads(corpo)["erro"])

    def test_get_index(self):
        indice = os.path.join(servidor.AQUI, "index.html")
        if not os.path.isfile(indice):
            self.skipTest("tela/index.html ainda não existe")
        status, h, corpo = self.pedir("GET", "/")
        self.assertEqual(status, 200)
        self.assertTrue(h["Content-Type"].startswith("text/html"))
        self.assertIn("default-src 'self'", h["Content-Security-Policy"])
        self.assertIn("frame-ancestors 'none'", h["Content-Security-Policy"])
        self.assertEqual(h["X-Frame-Options"], "DENY")
        self.assertEqual(h["Cross-Origin-Opener-Policy"], "same-origin")
        self.assertEqual(h["Cross-Origin-Resource-Policy"], "same-origin")
        with open(indice, "rb") as f:
            self.assertEqual(corpo, f.read())
        # a página em si não precisa do cabeçalho da tela
        self.assertEqual(self.pedir("GET", "/", cabecalhos={"X-MeuWhats": None})[0], 200)


# ---------------------------------------------------------------- inicialização

class FalsoServidor:
    def __init__(self, endereco, handler):
        self.endereco = endereco
        self.fechado = False

    def serve_forever(self):
        FalsoServidor.parar.wait(5)
        raise KeyboardInterrupt

    def server_close(self):
        self.fechado = True


class TestMain(Base):
    def rodar(self, argv):
        abertos = []
        FalsoServidor.parar = threading.Event()

        def abrir(url):
            abertos.append(url)
            FalsoServidor.parar.set()
        if "--abrir" not in argv:
            FalsoServidor.parar.set()
        with mock.patch.object(servidor, "ServidorDaTela", FalsoServidor), \
                mock.patch.object(servidor, "webbrowser", types.SimpleNamespace(open=abrir)), \
                contextlib.redirect_stdout(io.StringIO()):
            servidor.main(argv)
        return abertos

    def test_abrir_abre_o_navegador_depois_de_subir(self):
        self.assertEqual(self.rodar(["--abrir"]), ["http://127.0.0.1:8742"])

    def test_sem_abrir_nao_abre(self):
        self.assertEqual(self.rodar([]), [])

    def test_segundo_servidor_na_mesma_porta_falha(self):
        # Com o SO_REUSEADDR padrão, no Windows o 2º bind passava e as duas telas dividiam a porta.
        primeiro = servidor.ServidorDaTela(("127.0.0.1", 0), servidor.Tela)
        self.addCleanup(primeiro.server_close)
        porta = primeiro.server_address[1]
        with self.assertRaises(OSError):
            servidor.ServidorDaTela(("127.0.0.1", porta), servidor.Tela).server_close()
        # Nem uma cópia antiga (HTTPServer comum, com SO_REUSEADDR) entra na porta desta.
        with self.assertRaises(OSError):
            ThreadingHTTPServer(("127.0.0.1", porta), servidor.Tela).server_close()

    def test_porta_ocupada_avisa_e_sai(self):
        # Tela antiga (sem a trava) já na porta: a nova recusa em vez de dividir.
        antiga = ThreadingHTTPServer(("127.0.0.1", 0), servidor.Tela)
        self.addCleanup(antiga.server_close)
        saida = io.StringIO()
        # Se a trava falhar, o serve_forever sai na hora: o teste falha em vez de travar.
        with mock.patch.object(servidor, "PORTA", antiga.server_address[1]), contextlib.redirect_stdout(saida), \
                mock.patch.object(servidor.ServidorDaTela, "serve_forever", side_effect=KeyboardInterrupt):
            with self.assertRaises(SystemExit) as fim:
                servidor.main([])
        self.assertEqual(fim.exception.code, 1)
        self.assertIn("a tela já está aberta?", saida.getvalue())

    def test_atalho_passa_abrir_e_nao_usa_start(self):
        with open(os.path.join(servidor.RAIZ, "abrir-tela.cmd"), "rb") as f:
            cmd = f.read()
        self.assertIn(b"servidor.py\" --abrir\r\n", cmd)
        self.assertNotIn(b"start \"\"", cmd)
        self.assertNotIn(b"\n", cmd.replace(b"\r\n", b""))   # só CRLF


class TestMotivoDaPonte(unittest.TestCase):
    def test_motivos(self):
        f = servidor.motivo_da_ponte
        self.assertEqual(f({"message": "Failed to download media: Mídia expirada e o celular não tem mais o arquivo"}),
                         "Mídia expirada e o celular não tem mais o arquivo")
        self.assertEqual(f({"message": "Failed to download media: x: o celular não respondeu"}), "O celular não respondeu")
        self.assertEqual(f({"message": "Failed to download media: ponte sem conexão com o WhatsApp"}),
                         "Ponte sem conexão com o WhatsApp")
        genérico = "O WhatsApp não entregou essa mídia (pode ter expirado)."
        self.assertEqual(f({"message": "status 410"}), genérico)
        self.assertEqual(f({}), genérico)
        self.assertEqual(f(None), genérico)


class TestNomesNoMcp(Base):
    """As ferramentas do MCP também não podem mostrar nome de perfil como contato salvo."""

    def test_salvo_sai_limpo(self):
        self.assertEqual(wa.nome_para_mostrar(JID_TEL), "João Silva")
        self.assertEqual(wa.display_chat_name(JID_LID, None), "João Silva")

    def test_so_perfil_sai_com_til_e_telefone(self):
        self.assertEqual(wa.nome_para_mostrar(f"{LID_MARIA}@lid"), f"~ Maria ({TEL_MARIA})")
        self.assertEqual(wa.get_sender_name(LID_MARIA), f"~ Maria ({TEL_MARIA})")

    def test_nome_guardado_no_chat_nao_vale_em_conversa_individual(self):
        self.assertEqual(wa.display_chat_name(JID_ANA, "Ana Paula"), TEL_ANA)
        self.assertEqual(wa.display_chat_name(GRUPO, "Família Silva"), "Família Silva")


if __name__ == "__main__":
    unittest.main()
