"""Tela do MeuWhats: um WhatsApp Web local, só no PC.

Lê a cópia que a ponte grava (whatsapp-bridge/store/messages.db), sem escrever nela.
Responder passa pela própria ponte (127.0.0.1:8741/api/send), que obedece ao envio.conf.

Rodar:  uv --directory whatsapp-mcp-server run python ../tela/servidor.py [--abrir]
Abre em http://127.0.0.1:8742  (--abrir abre o navegador quando o servidor já está no ar)
"""
import argparse
import contextlib
import hashlib
import http.client
import json
import os
import re
import socket
import sqlite3
import sys
import threading
import unicodedata
import urllib.error
import urllib.request
import webbrowser
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, quote, urlparse

AQUI = os.path.dirname(os.path.abspath(__file__))
RAIZ = os.path.dirname(AQUI)
sys.path.insert(0, os.path.join(RAIZ, "whatsapp-mcp-server"))
import whatsapp as wa  # noqa: E402  (nomes da agenda, LID -> telefone)

PORTA = 8742
ENDERECO = f"http://127.0.0.1:{PORTA}"
PONTE = "http://127.0.0.1:8741/api"
STORE = os.path.realpath(os.path.join(RAIZ, "whatsapp-bridge", "store"))
MENSAGENS_DB = os.path.join(STORE, "messages.db")
ENVIO_CONF = os.path.join(RAIZ, "envio.conf")
HOSTS_OK = {f"127.0.0.1:{PORTA}", f"localhost:{PORTA}"}
TEMPO_ENVIO = 60          # segundos esperando a ponte no /send
TEMPO_DOWNLOAD = 90

# Resultado de chamar_ponte quando não houve resposta HTTP.
PONTE_DESLIGADA = 0       # conexão recusada: nada foi enviado
PONTE_INCERTA = -1        # tempo esgotado ou queda no meio: pode ter ido
ERRO_INCERTO = "Não deu para confirmar o envio. A mensagem pode ter saído: confira na conversa antes de mandar de novo."

OCULTO = "Número oculto"
JID_DE_CONVERSA = re.compile(r"[0-9A-Za-z.\-]+@(s\.whatsapp\.net|lid|g\.us)")
CHAVE_RESPONDIVEL = re.compile(r"p:[0-9]+|[0-9\-]+@g\.us")
# Só isto abre direto no navegador; o resto vai como download (octet-stream).
TIPOS_EM_LINHA = {
    ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif",
    ".webp": "image/webp", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg",
    ".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac", ".mp4": "video/mp4",
    ".3gp": "video/3gpp", ".webm": "video/webm",
}
CSP_API = "default-src 'none'; sandbox"
# Em toda resposta: sem moldura, sem adivinhar tipo, sem janela ou site de fora segurando a tela.
PROTECAO = [
    ("X-Frame-Options", "DENY"), ("X-Content-Type-Options", "nosniff"),
    ("Cross-Origin-Opener-Policy", "same-origin"), ("Cross-Origin-Resource-Policy", "same-origin"),
]
CSP_TELA = ("default-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; "
            "style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
@contextlib.contextmanager
def banco():
    """Conexão só de leitura, fechada ao sair do with (o with do sqlite3 sozinho não fecha)."""
    # Texto tolerante: byte UTF-8 inválido numa mensagem não derruba a lista nem a conversa.
    conexao = wa.conectar(f"file:{MENSAGENS_DB}?mode=ro", uri=True, timeout=5)
    try:
        yield conexao
    finally:
        conexao.close()


def eh_grupo(jid: str) -> bool:
    return jid.endswith("@g.us")


def usuario(jid: str) -> str:
    return jid.split("@")[0].split(":")[0]


def lid_sem_telefone(jid: str) -> bool:
    """LID que a agenda não sabe de que telefone é."""
    return (jid or "").endswith("@lid") and wa.phone_of(jid) == usuario(jid)


def chave_de(jid: str) -> str:
    """Uma conversa por pessoa: o WhatsApp grava a mesma pessoa por telefone e por LID."""
    if eh_grupo(jid) or "@" not in jid or jid.endswith(("@broadcast", "@bot", "@newsletter")):
        return jid
    return "p:" + wa.phone_of(jid)


def pode_responder(chave: str) -> bool:
    """Só pessoa e grupo; status, canal e robô ficam só para ler."""
    return bool(CHAVE_RESPONDIVEL.fullmatch(chave or ""))


def jids_da_chave(chave: str) -> list:
    if chave.startswith("p:"):
        return wa.direct_chat_jids(chave[2:])
    return [chave]


def modo_de_envio() -> str:
    """Igual ao modoDeEnvio da ponte (a regra mora no whatsapp.py, a mesma do servidor MCP)."""
    return wa.modo_de_envio(ENVIO_CONF)


def ponte_ligada() -> bool:
    """Ponte de pé E ligada ao WhatsApp. Sem internet ela atende na porta, mas não envia nem baixa."""
    # Conexão cortada no meio não é ponte desligada (a ponte de antes de 30/11 respondia sem ler
    # o corpo, e o Windows cortava ~2% das vezes): tenta mais uma vez antes de dar o aviso.
    for _ in range(2):
        status, corpo = chamar_ponte("/status", {}, tempo=2)
        if status != PONTE_INCERTA:
            break
    if status == 200:
        try:
            return bool(json.loads(corpo).get("conectado"))
        except (ValueError, AttributeError):
            return False
    # Ponte antiga, sem /api/status: atender já basta (como antes)
    return status == 404


MOTIVOS_CONHECIDOS = ("celular", "Mídia expirada", "sem conexão")


def motivo_da_ponte(dado) -> str:
    """Erro de download para a tela: os motivos em português da ponte passam; o resto vira genérico."""
    msg = dado.get("message") if isinstance(dado, dict) else None
    if isinstance(msg, str):
        for conhecido in MOTIVOS_CONHECIDOS:
            i = msg.find(conhecido)
            if i >= 0:
                frase = msg[msg.rfind(": ", 0, i) + 2 if msg.rfind(": ", 0, i) >= 0 else 0:].strip()
                return (frase[:1].upper() + frase[1:])[:200]
    return "O WhatsApp não entregou essa mídia (pode ter expirado)."


def telefone_legivel(numero: str) -> str:
    """5521999990000 -> +55 21 99999-0000. Outro formato (LID, número de fora) fica como está."""
    if numero.isdigit() and numero.startswith("55") and len(numero) in (12, 13):
        ddd, resto = numero[2:4], numero[4:]
        return f"+55 {ddd} {resto[:-4]}-{resto[-4:]}"
    return numero


# Nome salvo = o da agenda do dono (full_name). Nome de perfil (push) e de empresa é a própria pessoa
# quem escolhe: qualquer estranho pode se chamar "Mãe" ou "Banco X". Como no app do WhatsApp, esse
# nome vem com "~ " na frente e o telefone fica à vista.
NAO_SALVO = "~ "


def _nome_util(nome) -> str:
    nome = (nome or "").strip() if isinstance(nome, str) else ""
    return "" if nome.isdigit() else nome


def nome_de_pessoa(numero: str, guardados=(), telefone=None):
    """(nome, salvo) da conversa de uma pessoa ("p:<numero>").

    `guardados` são os chats.name das formas dessa pessoa: a ponte guarda ali, para quem não
    está salvo, o nome de perfil. Por isso chats.name só vale como salvo se for igual ao da agenda
    (e aí o da agenda já ganha). `telefone` é o telefone legível, ou None para número oculto.
    """
    nome, salvo = wa.get_contact_name_info(numero)
    if salvo and _nome_util(nome):
        return _nome_util(nome), True
    perfil = _nome_util(nome) or next((n for n in map(_nome_util, guardados) if n), "")
    if perfil:
        return NAO_SALVO + perfil, False
    return telefone or OCULTO, False


def autor_de(sender: str) -> dict:
    """Quem falou num grupo: autor, autorSalvo, autorTelefone (legível; None se oculto) e autorId."""
    oculto = lid_sem_telefone(sender)
    telefone = None if oculto else telefone_legivel(wa.phone_of(sender))
    nome, salvo = wa.get_contact_name_info(sender)
    nome = _nome_util(nome)
    if salvo and nome:
        autor = nome
    elif nome:
        autor, salvo = NAO_SALVO + nome, False
    else:
        autor, salvo = telefone or OCULTO, False
    return {"autor": autor, "autorSalvo": salvo, "autorTelefone": telefone, "autorId": wa.phone_of(sender)}


SEM_AUTOR = {"autor": None, "autorSalvo": None, "autorTelefone": None, "autorId": None}


def nome_da_conversa(jid: str, guardado):
    """(nome, salvo) de uma conversa vista sozinha (busca). salvo é None em grupo, canal etc."""
    chave = chave_de(jid)
    if chave.startswith("p:"):
        telefone = None if lid_sem_telefone(jid) else telefone_legivel(chave[2:])
        return nome_de_pessoa(chave[2:], [guardado], telefone)
    nome = wa.display_chat_name(jid, guardado)
    return nome, None


def resumo(conteudo, midia) -> str:
    if conteudo:
        return conteudo
    return {"image": "📷 Foto", "video": "🎬 Vídeo", "audio": "🎤 Áudio", "document": "📄 Documento"}.get(midia or "", "")


# ---------------------------------------------------------------- nome do arquivo, igual à ponte
# Cópia do nomeDeArquivoSeguro e do componenteSeguro do main.go, para achar o arquivo que a
# ponte salvou. A trava de verdade é o _na_pasta; nome diferente só custa um pedido à ponte.
# Vale também para a tabela Unicode: o Go e o unicodedata podem discordar num caractere muito
# novo (Cf num, não no outro); o efeito é só a ponte baixar de novo.

def _separador(b: int) -> bool:
    return b in (0x2F, 0x5C)   # / e \


def _prefixo_go(s: bytes, prefixo: bytes) -> bool:
    """pathHasPrefixFold do Go: sem caixa, / e \\ iguais, e depois do prefixo vem separador."""
    if len(s) < len(prefixo):
        return False
    for a, b in zip(s, prefixo):
        if _separador(b):
            if not _separador(a):
                return False
        elif bytes([a]).upper() != bytes([b]).upper():
            return False
    return len(s) == len(prefixo) or _separador(s[len(prefixo)])


def _unc_go(p: bytes, inicio: int) -> int:
    contagem = 0
    for i in range(inicio, len(p)):
        if _separador(p[i]):
            contagem += 1
            if contagem == 2:
                return i
    return len(p)


def _volume_valido_go(p: bytes, n: int) -> int:
    return 0 if b".." in re.split(rb"[/\\]", p[:n]) else n


def _volume_go(p: bytes) -> int:
    """volumeNameLen do Go no Windows (a ponte roda no Windows)."""
    if len(p) >= 2 and p[1] == 0x3A:          # "C:" (qualquer 1º byte, como no Go)
        return 2
    if not p or not _separador(p[0]):
        return 0
    if _prefixo_go(p, b"\\\\.") or _prefixo_go(p, b"\\\\?") or _prefixo_go(p, b"\\??"):
        if len(p) == 3:
            return 3
        if _prefixo_go(p[4:], b"UNC"):
            return _volume_valido_go(p, _unc_go(p, 8))
        resto = p[4:]
        fim = next((i for i, b in enumerate(resto) if _separador(b)), None)
        return _volume_valido_go(p, len(p) if fim is None else 4 + fim)
    if len(p) >= 2 and _separador(p[1]):      # \\host\share
        return _volume_valido_go(p, _unc_go(p, 2))
    return 0


def _base_go(caminho: str) -> str:
    """filepath.Base do Go no Windows, byte a byte."""
    p = caminho.encode("utf-8", "surrogatepass")
    if not p:
        return "."
    while p and _separador(p[-1]):
        p = p[:-1]
    p = p[_volume_go(p):]
    p = p[max(p.rfind(b"/"), p.rfind(b"\\")) + 1:]
    return p.decode("utf-8", "surrogatepass") if p else "\\"


def _controle_go(c: str) -> bool:
    """unicode.IsControl do Go: só C0, DEL e C1."""
    o = ord(c)
    return o < 0x20 or 0x7F <= o <= 0x9F


def _formato_go(c: str) -> bool:
    """unicode.Cf do Go (formato invisível, ex.: U+202E, que disfarça a extensão)."""
    return unicodedata.category(c) == "Cf"


def nome_de_arquivo_seguro(nome: str):
    """nomeDeArquivoSeguro da ponte: só o nome final, sem controle, Cf nem :/\\<>"|?*. None se vazio, . ou .."""
    nome = _base_go((nome or "").replace("\\", "/"))
    nome = "".join(c for c in nome if not _controle_go(c) and not _formato_go(c) and c not in ':/\\<>"|?*')
    nome = nome.strip(wa.ESPACOS_GO)
    return None if nome in ("", ".", "..") else nome


_FORA_DO_COMPONENTE = re.compile(r"[^0-9A-Za-z.@_\-]")


def componente_seguro(s: str):
    """componenteSeguro da ponte: fora de [0-9A-Za-z.@_-] vira "_". None se vazio, . ou .."""
    s = _FORA_DO_COMPONENTE.sub("_", s or "")
    return None if s in ("", ".", "..") else s


def prefixo_do_id(mid: str) -> str:
    """24 hex minúsculos do sha256 do id: um arquivo por mensagem, mesmo no NTFS (sem caixa)."""
    return hashlib.sha256(mid.encode("utf-8", "surrogatepass")).hexdigest()[:24]


def nome_no_disco(mid: str, nome: str) -> str:
    """Como a ponte salva a mídia: <prefixo do id>_<nome limpo>."""
    return f"{prefixo_do_id(mid)}_{nome}"


# ---------------------------------------------------------------- consultas

def estado():
    with banco() as c:
        ultima = c.execute("SELECT max(timestamp) FROM messages").fetchone()[0]
    return {"ponte": ponte_ligada(), "ultima": ultima, "envio": modo_de_envio()}


def conversas(q: str):
    with banco() as c:
        chats = c.execute("SELECT jid, name, last_message_time FROM chats").fetchall()
        ultimas = {
            r[0]: r[1:]
            for r in c.execute(
                "SELECT chat_jid, content, media_type, is_from_me, sender, max(timestamp) "
                "FROM messages GROUP BY chat_jid"
            )
        }
    juntas = {}
    com_mensagem = set()
    for jid, nome, _ in chats:
        if jid.endswith(("@broadcast", "@bot")):
            continue
        chave = chave_de(jid)
        ult = ultimas.get(jid)
        quando = ult[4] if ult else None
        if ult:
            com_mensagem.add(chave)
        item = juntas.setdefault(chave, {"chave": chave, "nome": None, "quando": None, "grupo": eh_grupo(jid),
                                         "texto": "", "deMim": False, **SEM_AUTOR,
                                         "_temTelefone": False, "_guardados": []})
        if not lid_sem_telefone(jid):
            item["_temTelefone"] = True
        if chave.startswith("p:"):
            item["_guardados"].append(nome)   # o nome sai depois, com a agenda (nome_de_pessoa)
        else:
            nome = wa.display_chat_name(jid, nome)
            if nome and not nome.isdigit() and not item["nome"]:
                item["nome"] = nome
        if quando and (item["quando"] is None or quando > item["quando"]):
            item["quando"] = quando
            if ult:
                item["texto"] = resumo(ult[0], ult[1])
                item["deMim"] = bool(ult[2])
                item.update(SEM_AUTOR if ult[2] or not item["grupo"] else autor_de(ult[3]))
    # Conversa sem nenhuma mensagem guardada (vem da sincronização inicial) não aparece, como no app.
    lista = [i for i in juntas.values() if i["chave"] in com_mensagem]
    for item in lista:
        tem_telefone = item.pop("_temTelefone")
        guardados = item.pop("_guardados")
        item["oculto"] = False
        item["salvo"] = None   # só pessoa tem agenda; grupo e canal ficam como estão
        if item["chave"].startswith("p:"):
            # LID sem telefone conhecido: o número não é telefone, não mostra.
            item["oculto"] = not tem_telefone
            item["telefone"] = telefone_legivel(item["chave"][2:]) if tem_telefone else None
            item["nome"], item["salvo"] = nome_de_pessoa(item["chave"][2:], guardados, item["telefone"])
        if not item["nome"] or item["nome"].isdigit():
            item["nome"] = item.get("telefone") or (OCULTO if item["oculto"] else item["chave"])
        item["podeResponder"] = pode_responder(item["chave"])
    if q:
        ql = q.lower()
        lista = [i for i in lista if ql in (i["nome"] or "").lower() or ql in i["chave"]]
    lista.sort(key=lambda i: i["quando"] or "", reverse=True)
    return lista[:400]


def mensagem_json(r, grupo: bool, reacoes=None):
    mid, chat, sender, conteudo, quando, de_mim, midia, arquivo, seq, editada, apagada = r
    return {
        "id": mid, "seq": seq, "chat": chat, "texto": conteudo or "", "quando": quando, "deMim": bool(de_mim),
        "midia": midia or None, "arquivo": arquivo or None,
        # Só a ponte nova grava edição, apagada e reação; na antiga ficam False e [].
        "editada": bool(editada), "apagada": bool(apagada), "reacoes": reacoes or [],
        **(SEM_AUTOR if de_mim or not grupo else autor_de(sender)),
    }


def colunas(esq) -> str:
    """seq = rowid: cresce na ordem em que a ponte gravou, mesmo se o horário da mensagem for antigo.
    edited_at/deleted_at só existem na ponte nova: na antiga vão NULL."""
    editada = "edited_at" if esq.editada else "NULL"
    apagada = "deleted_at" if esq.apagada else "NULL"
    return ("id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, rowid AS seq, "
            f"{editada} AS editada, {apagada} AS apagada")


def reacoes_de(c, esq, linhas) -> dict:
    """{(id, chat): [{"emoji", "autor"}]} das mensagens das linhas, pela tabela reactions (só a ponte nova)."""
    if not esq.reacoes or not linhas:
        return {}
    ids = sorted({r[0] for r in linhas})
    chats_das = {}
    for r in linhas:
        chats_das.setdefault(r[0], set()).add(r[1])
    saida = {}
    for i in range(0, len(ids), 500):   # abaixo do limite de parâmetros do SQLite antigo (999)
        lote = ids[i:i + 500]
        marcas = ",".join("?" * len(lote))
        for mid, chat, quem, emoji in c.execute(
            f"SELECT message_id, chat_jid, sender, emoji FROM reactions WHERE message_id IN ({marcas}) "
            "ORDER BY timestamp, sender", lote,
        ):
            if not emoji:
                continue
            # A mesma pessoa pode estar gravada por telefone e por LID: casa pela conversa (chave_de).
            for alvo in chats_das.get(mid, ()):
                if chat == alvo or chave_de(chat or "") == chave_de(alvo):
                    saida.setdefault((mid, alvo), []).append({"emoji": emoji, "autor": autor_de(quem or "")["autor"]})
    return saida


def mensagens(chave: str, antes: str = "", antes_id: str = "", desde=None, limite: int = 60):
    jids = jids_da_chave(chave)
    marcas = ",".join("?" * len(jids))
    params = list(jids)
    with banco() as c:
        esq = wa.esquema_do_banco(c)
        base = f"SELECT {colunas(esq)} FROM messages WHERE chat_jid IN ({marcas})"
        if desde is not None:
            # As primeiras gravadas depois de "desde" (nenhuma pula), devolvidas na ordem do horário.
            sql = f"SELECT * FROM ({base} AND rowid > ? ORDER BY rowid LIMIT ?) ORDER BY timestamp, id"
            params += [desde, limite]
        else:
            filtro = ""
            if antes and antes_id:
                filtro = " AND (timestamp < ? OR (timestamp = ? AND id < ?))"
                params += [antes, antes, antes_id]
            elif antes:
                filtro = " AND timestamp < ?"
                params += [antes]
            sql = f"{base}{filtro} ORDER BY timestamp DESC, id DESC LIMIT ?"
            params += [limite]
        linhas = c.execute(sql, params).fetchall()
        reacoes = reacoes_de(c, esq, linhas)
    if desde is None:
        linhas.reverse()
    grupo = eh_grupo(chave)
    return [mensagem_json(r, grupo, reacoes.get((r[0], r[1]))) for r in linhas]


def busca(q: str):
    with banco() as c:
        esq = wa.esquema_do_banco(c)
        linhas = c.execute(
            f"SELECT {colunas(esq)} FROM messages WHERE content LIKE ? "
            "AND chat_jid NOT LIKE '%@broadcast' AND chat_jid NOT LIKE '%@newsletter' AND chat_jid NOT LIKE '%@bot' "
            "ORDER BY timestamp DESC LIMIT 80",
            [f"%{q}%"],
        ).fetchall()
        nomes = dict(c.execute("SELECT jid, name FROM chats").fetchall())
        reacoes = reacoes_de(c, esq, linhas)
    saida = []
    for r in linhas:
        m = mensagem_json(r, eh_grupo(r[1]), reacoes.get((r[0], r[1])))
        m["chave"] = chave_de(r[1])
        m["conversa"], m["conversaSalva"] = nome_da_conversa(r[1], nomes.get(r[1]))
        saida.append(m)
    return saida


def destino_da_chave(chave: str) -> str:
    """Para quem responder: a forma (telefone ou LID) da conversa mais recente da pessoa."""
    jids = jids_da_chave(chave)
    marcas = ",".join("?" * len(jids))
    with banco() as c:
        r = c.execute(
            f"SELECT chat_jid FROM messages WHERE chat_jid IN ({marcas}) ORDER BY timestamp DESC LIMIT 1", jids
        ).fetchone()
    if r:
        return r[0]
    if chave.startswith("p:"):
        return chave[2:]
    return chave


def chamar_ponte(caminho: str, corpo: dict, tempo: float = TEMPO_ENVIO):
    """(status HTTP, corpo). Sem resposta: PONTE_DESLIGADA (recusou) ou PONTE_INCERTA (pode ter feito).

    Leva o token da ponte (store/api_token; a ponte antiga não tem, e vai sem). Em 401 relê o
    token, que a ponte pode ter gerado de novo, e tenta mais uma vez: no 401 nada foi feito.
    """
    token = wa.token_da_ponte()
    status, resposta = _chamar_ponte_uma_vez(caminho, corpo, tempo, token)
    if status == 401:
        novo = wa.token_da_ponte(reler=True)
        if novo != token:
            status, resposta = _chamar_ponte_uma_vez(caminho, corpo, tempo, novo)
    return status, resposta


def _chamar_ponte_uma_vez(caminho: str, corpo: dict, tempo: float, token):
    req = urllib.request.Request(
        PONTE + caminho, data=json.dumps(corpo).encode("utf-8"),
        headers={"Content-Type": "application/json", **wa.cabecalho_da_ponte(token)}, method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=tempo) as resp:
            return resp.status, resp.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        try:
            return e.code, e.read().decode("utf-8", "replace")
        except (OSError, http.client.HTTPException):
            return e.code, ""
    except urllib.error.URLError as e:
        recusou = isinstance(e.reason, ConnectionRefusedError)
        return (PONTE_DESLIGADA if recusou else PONTE_INCERTA), ""
    except ConnectionRefusedError:
        return PONTE_DESLIGADA, ""
    except (OSError, http.client.HTTPException):
        return PONTE_INCERTA, ""


def enviar(chave: str, texto: str):
    if not pode_responder(chave):
        return 400, {"ok": False, "erro": "Não dá para responder nesta conversa."}
    texto = (texto or "").strip()
    if not texto:
        return 400, {"ok": False, "erro": "Mensagem vazia."}
    if modo_de_envio() == "nenhum":
        return 403, {"ok": False, "erro": "Envio desligado no envio.conf (somente leitura)."}
    status, corpo = chamar_ponte("/send", {"recipient": destino_da_chave(chave), "message": texto}, TEMPO_ENVIO)
    if status == PONTE_DESLIGADA:
        return 503, {"ok": False, "erro": "A ponte com o WhatsApp está desligada."}
    if status == PONTE_INCERTA:
        return 504, {"ok": False, "incerto": True, "erro": ERRO_INCERTO}
    incerto = False
    try:
        dado = json.loads(corpo)
        ok, msg = bool(dado.get("success")), dado.get("message", "")
        if not ok:
            # Erro depois de a mensagem sair (ex.: caiu antes do recibo): pode ter ido.
            if "incerto" in dado:
                incerto = dado["incerto"] is True
            else:   # ponte antiga, sem o campo
                incerto = isinstance(msg, str) and msg.startswith("Error sending message")
    except (ValueError, AttributeError):
        ok, msg = False, corpo.strip()
    if incerto:
        return 504, {"ok": False, "incerto": True, "erro": ERRO_INCERTO}
    return (200 if ok else 502), {"ok": ok, "erro": None if ok else (msg or "A ponte recusou o envio.")}


def _na_pasta(caminho: str, pasta: str):
    """Caminho real, se o arquivo estiver direto na pasta da conversa (nem acima, nem em subpasta)."""
    real = os.path.realpath(caminho)
    if os.path.normcase(os.path.dirname(real)) != os.path.normcase(os.path.realpath(pasta)):
        return None
    return real if os.path.isfile(real) else None


def localizar_midia(chat: str, mid: str):
    """(caminho, media_type, nome para baixar, erro): o arquivo já baixado na pasta da conversa, senão pede à ponte."""
    if not JID_DE_CONVERSA.fullmatch(chat or "") or not mid:
        return None, None, None, "Conversa ou mensagem inválida."
    with banco() as c:
        r = c.execute(
            "SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?", [mid, chat]
        ).fetchone()
    if not r or not r[0]:
        return None, None, None, "Mensagem sem mídia."
    pasta = os.path.join(STORE, componente_seguro(chat))   # o padrão do jid garante que não é vazio
    # Mesmo caminho que a ponte usa: <sha256 do id>_<nome limpo>. Nome que não limpa: direto à ponte.
    nome = nome_de_arquivo_seguro(r[1] or "")
    local = os.path.join(pasta, nome_no_disco(mid, nome)) if nome else None
    if local is None or not os.path.isfile(local):
        status, corpo = chamar_ponte("/download", {"message_id": mid, "chat_jid": chat}, TEMPO_DOWNLOAD)
        if status == PONTE_DESLIGADA:
            return None, None, None, "A ponte está desligada; a mídia ainda não foi baixada."
        if status == PONTE_INCERTA:
            return None, None, None, "A ponte não respondeu a tempo; tente de novo."
        try:
            dado = json.loads(corpo)
        except ValueError:
            dado = {}
        if not isinstance(dado, dict) or not dado.get("success"):
            return None, None, None, motivo_da_ponte(dado)
        caminho = dado.get("path")
        local = caminho if isinstance(caminho, str) and caminho else local
    # A trava de verdade: o arquivo tem de estar direto na pasta desta conversa.
    real = _na_pasta(local, pasta) if local else None
    if not real:
        return None, None, None, "Arquivo fora da pasta da ponte."
    return real, r[0], nome, None


def arquivo_da_midia(chat: str, mid: str):
    caminho, _, _, erro = localizar_midia(chat, mid)
    return caminho, erro


def disposicao(nome: str) -> str:
    """attachment com nome ASCII de reserva e o nome inteiro em filename* (RFC 6266)."""
    nome = nome or "arquivo"
    reserva = "".join(c for c in nome if 32 <= ord(c) < 127 and c not in '"\\') or "arquivo"
    return f"attachment; filename=\"{reserva}\"; filename*=UTF-8''{quote(nome, safe='')}"


# ---------------------------------------------------------------- servidor

class Tela(BaseHTTPRequestHandler):
    server_version = "MeuWhatsTela"
    _cabecalho_enviado = False

    def log_message(self, *args):  # não loga conteúdo de mensagem
        pass

    def _host_ok(self) -> bool:
        # Bloqueia DNS rebinding: só atende quem chamou pelo endereço local.
        return self.headers.get("Host", "") in HOSTS_OK

    def _pedido_da_tela(self) -> bool:
        # Leitura também só pela tela: cabeçalho próprio e nada de navegação ou moldura vinda de fora.
        if self.headers.get("X-MeuWhats") != "1":
            return False
        site = self.headers.get("Sec-Fetch-Site")
        if site is not None and site != "same-origin":
            return False
        destino = self.headers.get("Sec-Fetch-Dest")
        return destino is None or destino.lower() not in ("document", "iframe", "frame")

    def _comecar(self, status: int, cabecalhos: list):
        """Status e cabeçalhos de uma vez; daqui em diante não dá para mandar outra resposta."""
        self._cabecalho_enviado = True
        self.send_response(status)
        for nome, valor in PROTECAO + cabecalhos:
            self.send_header(nome, valor)
        self.end_headers()

    def _json(self, status: int, dado):
        if self._cabecalho_enviado:
            self.close_connection = True
            return
        corpo = json.dumps(dado, ensure_ascii=False).encode("utf-8")
        self._comecar(status, [
            ("Content-Type", "application/json; charset=utf-8"), ("Cache-Control", "no-store"),
            ("Content-Security-Policy", CSP_API), ("Content-Length", str(len(corpo))),
        ])
        self.wfile.write(corpo)

    def _enviar_arquivo(self, f):
        while bloco := f.read(1 << 16):
            self.wfile.write(bloco)

    def do_GET(self):
        self._cabecalho_enviado = False
        try:
            self._get()
        except ConnectionError:   # o navegador desistiu (BrokenPipe/Reset/Aborted)
            self.close_connection = True
        except (sqlite3.Error, ValueError, OSError) as e:
            try:
                self._json(500, {"erro": f"Falha ao ler a cópia: {type(e).__name__}"})
            except OSError:
                self.close_connection = True

    def _get(self):
        if not self._host_ok():
            return self._json(403, {"erro": "host"})
        url = urlparse(self.path)
        if (url.path == "/api" or url.path.startswith("/api/")) and not self._pedido_da_tela():
            return self._json(403, {"erro": "Pedido recusado."})
        p = {k: v[0] for k, v in parse_qs(url.query).items()}
        if url.path in ("/", "/index.html"):
            with open(os.path.join(AQUI, "index.html"), "rb") as f:
                corpo = f.read()
            self._comecar(200, [
                ("Content-Type", "text/html; charset=utf-8"), ("Cache-Control", "no-store"),
                ("Content-Security-Policy", CSP_TELA), ("Content-Length", str(len(corpo))),
            ])
            self.wfile.write(corpo)
        elif url.path == "/api/estado":
            self._json(200, estado())
        elif url.path == "/api/conversas":
            self._json(200, conversas(p.get("q", "").strip()))
        elif url.path == "/api/mensagens":
            try:
                limite = max(1, min(int(p.get("limite", "60")), 200))
                desde = int(p["desde"]) if "desde" in p else None
            except ValueError:
                return self._json(400, {"erro": "limite ou desde inválido"})
            self._json(200, mensagens(p.get("chave", ""), p.get("antes", ""), p.get("antesId", ""), desde, limite))
        elif url.path == "/api/busca":
            q = p.get("q", "").strip()
            self._json(200, busca(q) if len(q) >= 2 else [])
        elif url.path == "/api/midia":
            self._midia(p.get("chat", ""), p.get("id", ""))
        else:
            self._json(404, {"erro": "não encontrado"})

    def _midia(self, chat: str, mid: str):
        caminho, tipo_midia, nome, erro = localizar_midia(chat, mid)
        if erro:
            return self._json(404, {"erro": erro})
        tipo = TIPOS_EM_LINHA.get(os.path.splitext(caminho)[1].lower())
        if tipo_midia == "document":
            tipo = None
        with open(caminho, "rb") as f:
            # Tudo calculado antes do status: uma falha aqui ainda vira um 500 limpo.
            cabecalhos = [
                ("Content-Type", tipo or "application/octet-stream"),
                ("Content-Length", str(os.fstat(f.fileno()).st_size)),
                ("Cache-Control", "private, max-age=86400"),
                # O cache não serve a uma navegação de fora o que foi pedido pela tela.
                ("Vary", "X-MeuWhats, Sec-Fetch-Site, Sec-Fetch-Dest"),
                ("Content-Security-Policy", CSP_API),
            ]
            if not tipo:
                # Nome do banco, limpo como a ponte limpa (sem nome: "arquivo").
                cabecalhos.append(("Content-Disposition", disposicao(nome)))
            self._comecar(200, cabecalhos)
            self._enviar_arquivo(f)

    def do_POST(self):
        self._cabecalho_enviado = False
        try:
            self._post()
        except ConnectionError:
            self.close_connection = True

    def _post(self):
        # Só a própria tela envia: host local, origem local e o cabeçalho que um site de fora não manda sem permissão.
        origem = self.headers.get("Origin", "")
        if (not self._host_ok() or self.headers.get("X-MeuWhats") != "1"
                or (origem and origem.split("://", 1)[-1] not in HOSTS_OK)):
            return self._json(403, {"ok": False, "erro": "Origem recusada."})
        if urlparse(self.path).path != "/api/enviar":
            return self._json(404, {"ok": False, "erro": "não encontrado"})
        try:
            tamanho = min(int(self.headers.get("Content-Length", "0")), 64 * 1024)
            dado = json.loads(self.rfile.read(tamanho) or b"{}")
            if not isinstance(dado, dict):
                raise ValueError("corpo não é um objeto")
        except ValueError:
            return self._json(400, {"ok": False, "erro": "Pedido inválido."})
        try:
            status, resposta = enviar(str(dado.get("chave", "")), str(dado.get("texto", "")))
        except sqlite3.Error as e:
            return self._json(500, {"ok": False, "erro": f"Falha ao ler a cópia: {type(e).__name__}"})
        self._json(status, resposta)


class ServidorDaTela(ThreadingHTTPServer):
    """Porta só desta tela. O SO_REUSEADDR do HTTPServer, no Windows, deixa um 2º servidor
    abrir a mesma porta; sem ele (e com SO_EXCLUSIVEADDRUSE) o 2º recebe OSError."""
    allow_reuse_address = False

    def server_bind(self):
        exclusiva = getattr(socket, "SO_EXCLUSIVEADDRUSE", None)   # só existe no Windows
        if os.name == "nt" and exclusiva is not None:
            self.socket.setsockopt(socket.SOL_SOCKET, exclusiva, 1)
        super().server_bind()


def main(argv=None):
    parser = argparse.ArgumentParser(description="Tela do MeuWhats")
    parser.add_argument("--abrir", action="store_true", help="abre a tela no navegador")
    args = parser.parse_args(argv)
    if not os.path.isfile(MENSAGENS_DB):
        print("Não achei a cópia das mensagens:", MENSAGENS_DB)
        sys.exit(1)
    try:
        servidor = ServidorDaTela(("127.0.0.1", PORTA), Tela)
    except OSError as e:
        print(f"Não consegui usar a porta {PORTA} (a tela já está aberta?): {e}")
        sys.exit(1)
    print(f"Tela do MeuWhats em {ENDERECO}  (Ctrl+C para fechar)")
    if args.abrir:
        # Só depois de a porta estar aberta: o navegador já acha a tela.
        threading.Thread(target=webbrowser.open, args=(ENDERECO,), daemon=True).start()
    try:
        servidor.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        servidor.server_close()


if __name__ == "__main__":
    main()
