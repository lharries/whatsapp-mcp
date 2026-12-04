"""Testes do servidor MCP (whatsapp-mcp-server/whatsapp.py e main.py).

Mesma regra dos testes da tela: bancos de mentira numa pasta temporária e a ponte falsa numa
porta livre (a Base de test_servidor). Nunca toca em whatsapp-bridge/store nem na porta 8741.

Rodar:  uv --directory whatsapp-mcp-server run python -m unittest discover -s ../tela -v
"""
import asyncio
import importlib.util
import os
import re
import sqlite3
import sys
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import requests  # noqa: E402
import servidor  # noqa: E402
import whatsapp as wa  # noqa: E402
from test_servidor import (  # noqa: E402
    Base, PonteFalsa, TEL, LID, JID_TEL, JID_LID, GRUPO, TEL_ANA, JID_ANA,
)

MAIN_PY = os.path.join(servidor.RAIZ, "whatsapp-mcp-server", "main.py")
WHATSAPP_PY = os.path.join(servidor.RAIZ, "whatsapp-mcp-server", "whatsapp.py")


def carregar_main(modo: str):
    """main.py com o envio.conf de mentira no modo dado (não lê o envio.conf real)."""
    spec = importlib.util.spec_from_file_location(f"main_mcp_{modo}", MAIN_PY)
    modulo = importlib.util.module_from_spec(spec)
    with mock.patch.object(wa, "modo_de_envio", return_value=modo):
        spec.loader.exec_module(modulo)
    return modulo


def ferramentas(modulo) -> dict:
    return {f.name: f for f in asyncio.run(modulo.mcp.list_tools())}


# ---------------------------------------------------------------- 1. última mensagem (PRs 283 e 380)

class TestUltimaMensagem(Base):
    CHAT = "5521911112222@s.whatsapp.net"

    def test_mesmo_horario_nao_repete_a_conversa_e_pega_a_gravada_por_ultimo(self):
        quando = "2026-11-28 10:00:00-03:00"
        self.gravar(("e1", self.CHAT, "5521911112222", "primeira", quando, 0, None, None),
                    ("e2", self.CHAT, "5521911112222", "segunda", quando, 0, None, None),
                    chats=[(self.CHAT, None, quando)])
        chats = wa.list_chats(limit=50)
        jids = [c.jid for c in chats]
        self.assertEqual(len(jids), len(set(jids)))              # antes: a conversa saía 2 vezes
        chat = next(c for c in chats if c.jid == self.CHAT)
        self.assertEqual((chat.last_message, chat.last_message_id), ("segunda", "e2"))

    def test_horario_da_conversa_diferente_da_mensagem_ainda_acha_a_ultima(self):
        # chats.last_message_time não bate com nenhuma mensagem (antes: última mensagem None)
        self.gravar(("d1", self.CHAT, "5521911112222", "velha", "2026-11-27 09:00:00-03:00", 0, None, None),
                    ("d2", self.CHAT, "5521911112222", "nova", "2026-11-27 10:00:00-03:00", 1, None, None),
                    chats=[(self.CHAT, None, "2026-11-28 23:59:59-03:00")])
        chat = next(c for c in wa.list_chats(limit=50) if c.jid == self.CHAT)
        self.assertEqual(chat.last_message, "nova")
        self.assertTrue(chat.last_is_from_me)
        self.assertEqual(wa.get_chat(self.CHAT).last_message, "nova")
        self.assertEqual(wa.get_direct_chat_by_contact("5521911112222").last_message, "nova")

    def test_list_chats_nos_dois_modos(self):
        com = wa.list_chats(limit=50)
        sem = wa.list_chats(limit=50, include_last_message=False)
        self.assertEqual([c.jid for c in com], [c.jid for c in sem])
        self.assertEqual(len(com), 5)
        self.assertTrue(all(c.last_message is None and c.last_message_id is None for c in sem))
        grupo = next(c for c in com if c.jid == GRUPO)
        self.assertEqual((grupo.last_message, grupo.last_message_id), ("café às 9", "g2"))

    def test_get_chat_sem_ultima_mensagem_nao_quebra(self):
        chat = wa.get_chat(GRUPO, include_last_message=False)   # antes: no such column: m.content -> None
        self.assertIsNotNone(chat)
        self.assertEqual(chat.name, "Família Silva")
        self.assertIsNone(chat.last_message)
        self.assertEqual(wa.get_chat(GRUPO).last_message, "café às 9")

    def test_get_chat_inexistente(self):
        self.assertIsNone(wa.get_chat("000@g.us"))
        self.assertIsNone(wa.get_chat("000@g.us", include_last_message=False))

    def test_get_last_interaction_mostra_o_id(self):
        texto = wa.get_last_interaction(TEL)
        self.assertIn("[Message ID: status1 - Chat JID: status@broadcast] status", texto)
        texto = wa.get_last_interaction(TEL_ANA)
        self.assertIn("[Message ID: a1 - Chat JID: " + JID_ANA + "] reunião amanhã", texto)


# ---------------------------------------------------------------- 2 e 3. get_contact_chats e limites (PRs 373 e 271)

class TestContatoELimites(Base):
    def test_get_contact_chats_uma_linha_por_conversa(self):
        # várias mensagens diferentes da mesma pessoa no grupo: antes, uma linha por mensagem
        self.gravar(*[(f"gx{i}", GRUPO, TEL, f"texto {i}", f"2026-11-24 0{i}:00:00-03:00", 0, None, None)
                      for i in range(5)])
        chats = wa.get_contact_chats(JID_TEL, limit=20)
        jids = [c.jid for c in chats]
        # telefone, LID, o grupo e o status que ela postou
        self.assertEqual(sorted(jids), sorted([JID_TEL, JID_LID, GRUPO, "status@broadcast"]))
        self.assertEqual(len(jids), len(set(jids)))
        # mais nova primeiro, com a última mensagem certa
        self.assertEqual(jids, ["status@broadcast", JID_LID, GRUPO, JID_TEL])
        self.assertEqual(chats[1].last_message_id, "l2")
        self.assertEqual(chats[2].last_message_id, "g2")

    def test_get_contact_chats_paginando_nao_repete(self):
        self.gravar(*[(f"gx{i}", GRUPO, TEL, f"texto {i}", f"2026-11-24 0{i}:00:00-03:00", 0, None, None)
                      for i in range(5)])
        paginas = [c.jid for p in range(5) for c in wa.get_contact_chats(LID, limit=1, page=p)]
        self.assertEqual(paginas, ["status@broadcast", JID_LID, GRUPO, JID_TEL])

    def test_negativo_e_recusado(self):
        chamadas = [
            lambda: wa.list_messages(limit=-1),
            lambda: wa.list_messages(page=-1),
            lambda: wa.list_messages(context_before=-1),
            lambda: wa.list_messages(context_after=-2),
            lambda: wa.list_chats(limit=-1),
            lambda: wa.list_chats(page=-3),
            lambda: wa.get_contact_chats(JID_TEL, limit=-1),
            lambda: wa.get_contact_chats(JID_TEL, page=-1),
            lambda: wa.get_message_context("t1", before=-1),
            lambda: wa.get_message_context("t1", after=-1),
            lambda: wa.list_chats(limit="muitos"),
        ]
        for chamar in chamadas:
            with self.assertRaises(ValueError):
                chamar()

    def test_zero_vale(self):
        self.assertEqual(wa.list_chats(limit=0), [])
        self.assertEqual(len(wa.list_chats(limit=2, page=0)), 2)

    def _muitas_mensagens(self, n: int):
        chat = "5521922223333@s.whatsapp.net"
        self.gravar(*[(f"m{i:04d}", chat, "5521922223333", f"n{i}", f"2026-10-01 10:{i // 60:02d}:{i % 60:02d}-03:00",
                       0, None, None) for i in range(n)],
                    chats=[(chat, None, "2026-10-01 10:05:00-03:00")])
        return chat

    def test_teto_do_limit_nas_mensagens(self):
        chat = self._muitas_mensagens(250)
        texto = wa.list_messages(chat_jid=chat, limit=1000, include_context=False)
        self.assertEqual(texto.count("Message ID:"), wa.LIMITE_MAXIMO)

    def test_teto_do_limit_nas_conversas(self):
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.executemany("INSERT INTO chats VALUES (?, ?, ?)",
                          [(f"1203630000{i:05d}@g.us", f"G{i}", "2026-01-01 10:00:00-03:00") for i in range(230)])
        c.close()
        self.assertEqual(len(wa.list_chats(limit=1000, include_last_message=False)), wa.LIMITE_MAXIMO)
        self.assertEqual(len(wa.list_chats(limit=1000)), wa.LIMITE_MAXIMO)

    def test_teto_do_contexto(self):
        chat = self._muitas_mensagens(60)
        ctx = wa.get_message_context("m0030", before=1000, after=1000)
        self.assertEqual((len(ctx.before), len(ctx.after)), (30, 29))   # o teto (200) não corta aqui
        with mock.patch.object(wa, "get_message_context", wraps=wa.get_message_context) as espiao:
            wa.list_messages(chat_jid=chat, limit=1, context_before=1000, context_after=1000)
        self.assertEqual(espiao.call_args[0][1:], (wa.CONTEXTO_MAXIMO, wa.CONTEXTO_MAXIMO))


# ---------------------------------------------------------------- timeout em toda chamada à ponte (PR 373)

class TestTempoDaPonte(Base):
    def test_todo_requests_tem_timeout(self):
        with open(WHATSAPP_PY, encoding="utf-8") as f:
            fonte = f.read()
        chamadas = re.findall(r"requests\.(?:post|get|put|delete|request)\((.*)\)", fonte)
        self.assertTrue(chamadas)
        for args in chamadas:
            self.assertIn("timeout=", args)

    def test_cada_funcao_manda_timeout(self):
        resposta = mock.Mock(status_code=200)
        resposta.json.return_value = {"success": True, "message": "ok", "path": "x"}
        arquivo = os.path.join(self.raiz, "foto.jpg")
        with open(arquivo, "wb") as f:
            f.write(b"x")
        with mock.patch.object(wa.requests, "post", return_value=resposta) as post:
            wa.send_message(TEL, "oi")
            wa.send_file(TEL, arquivo)
            wa.send_audio_message(TEL, self._ogg())
            wa.download_media("x", JID_TEL)
        self.assertEqual(post.call_count, 4)
        # com arquivo espera mais que os 10 min de escrita da ponte; o resto, o tempo normal
        esperado = [wa.TEMPO_PONTE, wa.TEMPO_PONTE_ARQUIVO, wa.TEMPO_PONTE_ARQUIVO, wa.TEMPO_PONTE]
        self.assertEqual([c.kwargs["timeout"] for c in post.call_args_list], esperado)
        self.assertGreater(wa.TEMPO_PONTE_ARQUIVO[1], 600)

    def _ogg(self):
        caminho = os.path.join(self.raiz, "voz.ogg")
        with open(caminho, "wb") as f:
            f.write(b"OggS")
        return caminho

    def test_ponte_travada_vira_aviso_de_incerto(self):
        PonteFalsa.atraso = 1.0
        PonteFalsa.respostas["/send"] = (200, {"success": True, "message": "ok"})
        with mock.patch.object(wa, "TEMPO_PONTE", (2, 0.2)):
            ok, msg = wa.send_message(TEL, "oi")
        self.assertFalse(ok)
        self.assertEqual(msg, wa.ERRO_INCERTO)

    def test_sem_conectar_nada_saiu(self):
        with mock.patch.object(wa.requests, "post", side_effect=requests.ConnectTimeout("x")):
            self.assertEqual(wa.send_message(TEL, "oi"), (False, wa.ERRO_SEM_CONEXAO))

    def test_resposta_que_nao_e_json(self):
        PonteFalsa.respostas["/send"] = (200, "isto não é json")
        ok, msg = wa.send_message(TEL, "oi")
        self.assertFalse(ok)
        self.assertIn("Error parsing response", msg)


# ---------------------------------------------------------------- 4 e 5. legenda e responder citando (PRs 200 e 277)

class TestEnvioNovo(Base):
    def setUp(self):
        super().setUp()
        PonteFalsa.respostas["/send"] = (200, {"success": True, "message": "Message sent"})
        self.arquivo = os.path.join(self.raiz, "foto.jpg")
        with open(self.arquivo, "wb") as f:
            f.write(b"x")

    def corpo_do_envio(self):
        envios = [c for p, c in PonteFalsa.chamadas if p == "/send"]
        self.assertEqual(len(envios), 1)
        return envios[0]

    def test_send_file_com_legenda_vai_no_campo_message(self):
        self.assertEqual(wa.send_file(TEL, self.arquivo, "olha a foto"), (True, "Message sent"))
        self.assertEqual(self.corpo_do_envio(),
                         {"recipient": TEL, "media_path": self.arquivo, "message": "olha a foto"})

    def test_send_file_sem_legenda_nao_manda_message(self):
        self.assertTrue(wa.send_file(TEL, self.arquivo)[0])
        self.assertNotIn("message", self.corpo_do_envio())

    def test_send_message_respondendo(self):
        self.assertTrue(wa.send_message(TEL, "sim", reply_to_message_id="t1")[0])
        self.assertEqual(self.corpo_do_envio(), {"recipient": TEL, "message": "sim", "reply_to_message_id": "t1"})

    def test_send_message_sem_responder_nao_manda_o_campo(self):
        self.assertTrue(wa.send_message(TEL, "sim")[0])
        self.assertEqual(self.corpo_do_envio(), {"recipient": TEL, "message": "sim"})

    def test_ponte_recusa_a_citada(self):
        PonteFalsa.respostas["/send"] = (400, "mensagem citada não encontrada")
        ok, msg = wa.send_message(TEL, "sim", reply_to_message_id="nao-existe")
        self.assertFalse(ok)
        self.assertIn("citada não encontrada", msg)

    def test_toda_mensagem_listada_mostra_o_id(self):
        texto = wa.list_messages(chat_jid=JID_ANA, include_context=False)
        self.assertIn("[Message ID: a1 - Chat JID: " + JID_ANA + "] reunião amanhã", texto)
        self.assertIn("[document - Message ID: a2 - Chat JID: " + JID_ANA + "]", texto)
        for linha in texto.strip().splitlines():
            self.assertIn("Message ID:", linha)

    def test_ferramentas_do_mcp(self):
        tudo = ferramentas(carregar_main("tudo"))
        self.assertIn("caption", tudo["send_file"].inputSchema["properties"])
        self.assertNotIn("caption", tudo["send_file"].inputSchema.get("required", []))
        self.assertIn("reply_to_message_id", tudo["send_message"].inputSchema["properties"])
        self.assertNotIn("reply_to_message_id", tudo["send_message"].inputSchema.get("required", []))
        # A trava do envio.conf continua: só texto não expõe arquivo; nenhum não expõe envio.
        texto = ferramentas(carregar_main("texto"))
        self.assertIn("send_message", texto)
        self.assertNotIn("send_file", texto)
        self.assertNotIn("send_audio_message", texto)
        nenhum = ferramentas(carregar_main("nenhum"))
        self.assertFalse({"send_message", "send_file", "send_audio_message"} & set(nenhum))

    def test_ferramentas_repassam_legenda_e_citacao(self):
        modulo = carregar_main("tudo")
        with mock.patch.object(modulo, "whatsapp_send_file", return_value=(True, "ok")) as arquivo, \
                mock.patch.object(modulo, "whatsapp_send_message", return_value=(True, "ok")) as texto:
            modulo.send_file(TEL, self.arquivo, caption="legenda")
            modulo.send_message(TEL, "oi", reply_to_message_id="t1")
        arquivo.assert_called_once_with(TEL, self.arquivo, "legenda")
        texto.assert_called_once_with(TEL, "oi", "t1")


# ---------------------------------------------------------------- 7. áudio temporário (PR 369)

class TestAudioTemporario(Base):
    def setUp(self):
        super().setUp()
        self.original = os.path.join(self.raiz, "recado.mp3")
        with open(self.original, "wb") as f:
            f.write(b"ID3")
        self.temporario = os.path.join(self.raiz, "convertido.ogg")

        def converter(entrada):
            self.assertEqual(entrada, self.original)
            with open(self.temporario, "wb") as f:
                f.write(b"OggS")
            return self.temporario
        conversor = mock.patch.object(wa.audio, "convert_to_opus_ogg_temp", side_effect=converter)
        conversor.start()
        self.addCleanup(conversor.stop)

    def test_apaga_o_convertido_depois_de_enviar(self):
        PonteFalsa.respostas["/send"] = (200, {"success": True, "message": "ok"})
        self.assertEqual(wa.send_audio_message(TEL, self.original), (True, "ok"))
        self.assertEqual([c["media_path"] for p, c in PonteFalsa.chamadas if p == "/send"], [self.temporario])
        self.assertFalse(os.path.exists(self.temporario))
        self.assertTrue(os.path.exists(self.original))       # o do usuário fica

    def test_apaga_mesmo_com_erro_da_ponte(self):
        PonteFalsa.respostas["/send"] = (500, "falhou")
        self.assertFalse(wa.send_audio_message(TEL, self.original)[0])
        self.assertFalse(os.path.exists(self.temporario))
        self.assertTrue(os.path.exists(self.original))

    def test_apaga_mesmo_com_ponte_desligada(self):
        with mock.patch.object(wa.requests, "post", side_effect=requests.ConnectionError("recusou")):
            self.assertFalse(wa.send_audio_message(TEL, self.original)[0])
        self.assertFalse(os.path.exists(self.temporario))
        self.assertTrue(os.path.exists(self.original))

    def test_ogg_do_usuario_nao_e_convertido_nem_apagado(self):
        PonteFalsa.respostas["/send"] = (200, {"success": True, "message": "ok"})
        ogg = os.path.join(self.raiz, "ja.ogg")
        with open(ogg, "wb") as f:
            f.write(b"OggS")
        self.assertTrue(wa.send_audio_message(TEL, ogg)[0])
        wa.audio.convert_to_opus_ogg_temp.assert_not_called()
        self.assertTrue(os.path.exists(ogg))


if __name__ == "__main__":
    unittest.main()
