import sqlite3
from datetime import datetime
from dataclasses import dataclass, field
from typing import Optional, List, Tuple
import os.path
import threading
import time
import requests
import json
import re
import audio
import sys


def _log(*partes):
    """Servidor MCP por stdio: a saída padrão é o canal do protocolo, então aviso vai para stderr."""
    print(*partes, file=sys.stderr)

# Espaços que o strings.TrimSpace do Go tira (unicode.White_Space; o isspace do Python pega também \x1c-\x1f).
ESPACOS_GO = ("\t\n\v\f\r \x85\xa0            "
              "    　")


def texto_tolerante(b: bytes) -> str:
    """Texto do banco sem derrubar a leitura: byte UTF-8 inválido (cliente modificado) vira �."""
    return b.decode("utf-8", "replace")


def conectar(*args, **kwargs) -> sqlite3.Connection:
    """sqlite3.connect com leitura tolerante de texto (toda conexão deste módulo e da tela)."""
    conn = sqlite3.connect(*args, **kwargs)
    conn.text_factory = texto_tolerante
    return conn


def modo_de_envio(caminho: str) -> str:
    """Igual ao modoDeEnvio da ponte: 1ª linha útil inteira, sem espaços e minúscula.

    "texto" ou "tudo"; qualquer outra coisa, arquivo ausente ou ilegível vale "nenhum".
    """
    try:
        with open(caminho, "rb") as f:
            conteudo = f.read().decode("utf-8", "replace")   # byte inválido não derruba
    except OSError:
        return "nenhum"
    for linha in conteudo.split("\n"):    # só \n quebra linha, como no Go
        linha = linha.strip(ESPACOS_GO).lower()
        if not linha or linha.startswith("#"):
            continue
        return linha if linha in ("texto", "tudo") else "nenhum"
    return "nenhum"


STORE_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store')
MESSAGES_DB_PATH = os.path.join(STORE_DIR, 'messages.db')
# Agenda que a própria bridge mantém (nome salvo e nome de perfil de quem fala nos grupos)
CONTACTS_DB_PATH = os.path.join(STORE_DIR, 'whatsapp.db')
# Token da API local que a ponte nova gera sozinha na 1ª partida (a ponte antiga não tem)
API_TOKEN_PATH = os.path.join(STORE_DIR, 'api_token')
# 8080 é a porta do CRM local; a bridge escuta só em 127.0.0.1:8741
WHATSAPP_API_BASE_URL = "http://127.0.0.1:8741/api"

# (conexão, leitura) nas chamadas à ponte. A leitura é longa porque a ponte sobe a mídia ao
# WhatsApp antes de responder; sem limite nenhum, uma ponte travada prendia o MCP para sempre.
TEMPO_PONTE = (5, 300)
# Envio com arquivo: a ponte pode levar até 10 min (WriteTimeout dela); esperar menos dava
# "pode ter saído" com o envio ainda em curso, e quem reenviasse duplicaria.
TEMPO_PONTE_ARQUIVO = (5, 660)
ERRO_INCERTO = ("Tempo esgotado esperando a ponte. A mensagem pode ter saído: confira na conversa "
                "antes de mandar de novo.")
ERRO_SEM_CONEXAO = "A ponte não atendeu a tempo; nada foi enviado."
# Resposta que não é JSON (o erro do requests herda do json, mas com simplejson instalado não).
_ERROS_DE_JSON = (json.JSONDecodeError, requests.exceptions.JSONDecodeError)

# Teto das listagens: o pedido vem do modelo, e LIMIT -1 no SQLite é "sem limite" (a tabela inteira).
LIMITE_MAXIMO = 200
# Contexto em volta de cada mensagem do list_messages (cada uma multiplica a saída).
CONTEXTO_MAXIMO = 20


def _inteiro_nao_negativo(nome: str, valor) -> int:
    try:
        numero = int(valor)
    except (TypeError, ValueError):
        raise ValueError(f"'{nome}' tem de ser um número inteiro, veio {valor!r}")
    if numero < 0:
        raise ValueError(f"'{nome}' tem de ser 0 ou mais, veio {numero}")
    return numero


def _paginacao(limit, page) -> Tuple[int, int]:
    """(limit, page) conferidos: negativo é recusado; limit acima do teto vira o teto."""
    limit = _inteiro_nao_negativo("limit", limit)
    page = _inteiro_nao_negativo("page", page)
    return min(limit, LIMITE_MAXIMO), page


def _teto(nome: str, valor, maximo: int) -> int:
    return min(_inteiro_nao_negativo(nome, valor), maximo)


# ---------------------------------------------------------------- token da API da ponte

_token = {"lido": False, "valor": None}
_token_trava = threading.Lock()
_TOKEN_VALIDO = re.compile(r"[\x21-\x7e]{1,512}")


def _ler_token() -> Optional[str]:
    """WHATSAPP_BRIDGE_TOKEN, senão o store/api_token; None se não há (ponte antiga)."""
    valor = os.environ.get("WHATSAPP_BRIDGE_TOKEN", "").strip()
    if not valor:
        try:
            with open(API_TOKEN_PATH, "rb") as f:
                valor = f.read(4096).decode("utf-8", "replace").strip()
        except OSError:
            return None
    if not valor:
        return None
    if not _TOKEN_VALIDO.fullmatch(valor):
        _log("Token da ponte com formato estranho: ignorado")   # nunca o valor no log
        return None
    return valor


def token_da_ponte(reler: bool = False) -> Optional[str]:
    """Token da API da ponte, lido uma vez e guardado; reler=True lê de novo (depois de um 401)."""
    with _token_trava:
        if reler or not _token["lido"]:
            _token.update(lido=True, valor=_ler_token())
        return _token["valor"]


def cabecalho_da_ponte(token: Optional[str]) -> dict:
    """Sem token (ponte antiga) vai sem o cabeçalho, como antes."""
    return {"Authorization": f"Bearer {token}"} if token else {}


def _post_ponte(caminho: str, payload: dict, tempo=None) -> requests.Response:
    """POST na ponte com o token. Em 401 relê o token (a ponte pode ter gerado outro) e tenta 1 vez mais.

    Repetir é seguro: no 401 a ponte recusa antes de fazer qualquer coisa.
    """
    url = f"{WHATSAPP_API_BASE_URL}{caminho}"
    token = token_da_ponte()
    response = requests.post(url, json=payload, headers=cabecalho_da_ponte(token), timeout=tempo or TEMPO_PONTE)
    if response.status_code == 401:
        novo = token_da_ponte(reler=True)
        if novo != token:
            response = requests.post(url, json=payload, headers=cabecalho_da_ponte(novo), timeout=tempo or TEMPO_PONTE)
    return response


# ---------------------------------------------------------------- esquema novo do messages.db

@dataclass(frozen=True)
class Esquema:
    """O que a ponte nova acrescenta ao messages.db. A antiga não tem nada disso, e tudo tem de
    funcionar sem: a coluna que falta vira NULL na consulta e a tabela que falta não é lida."""
    editada: bool = False    # messages.edited_at
    apagada: bool = False    # messages.deleted_at
    reacoes: bool = False    # tabela reactions


def esquema_do_banco(conn: sqlite3.Connection) -> Esquema:
    """Olha o banco desta conexão (duas consultas pequenas): a ponte pode ser trocada com o MCP no ar."""
    try:
        colunas = {linha[1] for linha in conn.execute("PRAGMA table_info(messages)")}
        reacoes = conn.execute(
            "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'reactions'"
        ).fetchone() is not None
    except sqlite3.Error:
        return Esquema()
    return Esquema("edited_at" in colunas, "deleted_at" in colunas, reacoes)


@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None
    edited_at: Optional[str] = None
    deleted_at: Optional[str] = None
    reactions: List[Tuple[str, str]] = field(default_factory=list)   # (emoji, quem reagiu)

    def __post_init__(self):
        if self.chat_name is not None:
            self.chat_name = display_chat_name(self.chat_jid, self.chat_name)

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None
    last_message_id: Optional[str] = None

    def __post_init__(self):
        self.name = display_chat_name(self.jid, self.name)

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]

def get_sender_name(sender_jid: str) -> str:
    # Só a agenda dá nome "confiável"; o resto sai marcado com "~" (ver nome_para_mostrar).
    return nome_para_mostrar(sender_jid)


@dataclass
class Agenda:
    lid_to_pn: dict
    pn_to_lids: dict
    names: dict  # telefone ou LID (sem @) -> nome salvo, senão nome de perfil
    # Quem de `names` tem nome SALVO (full_name/first_name: a agenda do dono). O resto é nome de
    # perfil (push) ou de empresa, escolhido pela própria pessoa: qualquer um pode se chamar "Mãe".
    saved: set = field(default_factory=set)

_agenda_cache = {"at": 0.0, "agenda": None}
_agenda_trava = threading.Lock()  # a tela atende em várias threads

def get_agenda() -> Agenda:
    """Agenda da bridge (whatsapp.db), relida a cada 30s para acompanhar a sincronização.

    O WhatsApp endereça boa parte das conversas e dos remetentes de grupo por LID,
    um identificador que não é o telefone. A bridge guarda o mapeamento LID -> telefone
    e os nomes; é daqui que sai o nome legível.
    """
    with _agenda_trava:
        if _agenda_cache["agenda"] is not None and time.monotonic() - _agenda_cache["at"] < 30:
            return _agenda_cache["agenda"]
        agenda = Agenda({}, {}, {})
        conn = None
        try:
            conn = conectar(f"file:{CONTACTS_DB_PATH}?mode=ro", uri=True)
            for lid, pn in conn.execute("SELECT lid, pn FROM whatsmeow_lid_map"):
                agenda.lid_to_pn[lid] = pn
                agenda.pn_to_lids.setdefault(pn, []).append(lid)
            for their_jid, first_name, full_name, push_name, business_name in conn.execute(
                "SELECT their_jid, first_name, full_name, push_name, business_name FROM whatsmeow_contacts"
            ):
                salvo = full_name or first_name
                name = salvo or push_name or business_name
                if name:
                    user = their_jid.split('@')[0]
                    agenda.names[user] = name
                    if salvo:
                        agenda.saved.add(user)
        except sqlite3.Error as e:
            _log(f"Database error while loading contacts: {e}")
            # Falhou (banco ocupado, por ex.): fica a última agenda boa e tenta de novo na próxima chamada.
            return _agenda_cache["agenda"] or agenda
        finally:
            if conn is not None:
                conn.close()
        _agenda_cache.update(at=time.monotonic(), agenda=agenda)
        return agenda

def _user(jid: str) -> str:
    return jid.split('@')[0].split(':')[0]

def phone_of(jid: str) -> str:
    """Telefone por trás de um LID, quando conhecido; senão o próprio identificador."""
    user = _user(jid)
    return get_agenda().lid_to_pn.get(user, user)

def get_contact_name(jid: str) -> Optional[str]:
    agenda = get_agenda()
    user = _user(jid)
    return agenda.names.get(agenda.lid_to_pn.get(user, user)) or agenda.names.get(user)

def get_contact_name_info(jid: str) -> Tuple[Optional[str], bool]:
    """(nome, salvo). salvo=True só para nome da agenda do dono (full_name/first_name).

    Procura no telefone, no próprio id e nos LIDs do telefone; um nome salvo em qualquer
    deles ganha de um nome de perfil. Sem nome: (None, False).
    """
    agenda = get_agenda()
    user = _user(jid)
    pn = agenda.lid_to_pn.get(user, user)
    candidatos = list(dict.fromkeys([pn, user, *agenda.pn_to_lids.get(pn, [])]))
    for u in candidatos:
        if u in agenda.saved and agenda.names.get(u):
            return agenda.names[u], True
    for u in candidatos:
        if agenda.names.get(u):
            return agenda.names[u], False
    return None, False

def sender_ids(phone_or_jid: str) -> List[str]:
    """Todas as formas em que a mesma pessoa pode estar gravada: telefone e LIDs."""
    agenda = get_agenda()
    user = _user(phone_or_jid)
    pn = agenda.lid_to_pn.get(user, user)
    return sorted({user, pn, *agenda.pn_to_lids.get(pn, [])})

def sender_values(phone_or_jid: str) -> List[str]:
    """Valores possíveis de messages.sender: a ponte grava o LID sem telefone como 'NNN@lid'."""
    ids = sender_ids(phone_or_jid)
    return ids + [f"{i}@lid" for i in ids]

def direct_chat_jids(phone_or_jid: str) -> List[str]:
    ids = sender_ids(phone_or_jid)
    return [f"{i}@s.whatsapp.net" for i in ids] + [f"{i}@lid" for i in ids]

def jids_named(query: str) -> List[str]:
    """JIDs de conversa individual cujo contato tem nome parecido com a busca."""
    q = query.lower()
    users = [u for u, n in get_agenda().names.items() if q in n.lower()]
    return sorted({j for u in users for j in direct_chat_jids(u)})

def nome_para_mostrar(jid: str) -> str:
    """Nome de pessoa para mostrar: o da agenda do dono; senão "~ nome do perfil (telefone)".

    Nome de perfil (push/empresa) é escolhido pela própria pessoa: um estranho pode se chamar
    "Mãe" ou o nome do banco. Por isso nunca sai igual a um contato salvo (como no app).
    """
    nome, salvo = get_contact_name_info(jid)
    telefone = phone_of(jid)
    if salvo:
        return nome
    if nome:
        return f"~ {nome} ({telefone})"
    return telefone

def display_chat_name(jid: str, stored_name: Optional[str]) -> Optional[str]:
    # Grupo, status, canal: o nome guardado. Conversa individual: só a agenda vale, porque o
    # chats.name de quem não está salvo é o nome de perfil que a própria pessoa escolheu.
    if jid.endswith(('@s.whatsapp.net', '@lid')):
        return nome_para_mostrar(jid)
    return stored_name

def _in(column: str, values: List[str]) -> str:
    return f"{column} IN ({','.join('?' * len(values))})"


# ---------------------------------------------------------------- montagem das consultas

def _colunas_da_mensagem(esq: Esquema, m: str = "messages", c: str = "chats") -> str:
    """As 10 colunas de _mensagem_da_linha; edited_at/deleted_at viram NULL na ponte antiga."""
    editada = f"{m}.edited_at" if esq.editada else "NULL"
    apagada = f"{m}.deleted_at" if esq.apagada else "NULL"
    return (f"{m}.timestamp, {m}.sender, {c}.name, {m}.content, {m}.is_from_me, {c}.jid, {m}.id, "
            f"{m}.media_type, {editada}, {apagada}")


def _mensagem_da_linha(r) -> Message:
    return Message(
        timestamp=datetime.fromisoformat(r[0]),
        sender=r[1],
        chat_name=r[2],
        content=r[3],
        is_from_me=r[4],
        chat_jid=r[5],
        id=r[6],
        media_type=r[7],
        edited_at=r[8],
        deleted_at=r[9],
    )


def _mesma_conversa(a: str, b: str) -> bool:
    """A mesma pessoa pode estar gravada por telefone e por LID."""
    if a == b:
        return True
    pessoa = ('@s.whatsapp.net', '@lid')
    return a.endswith(pessoa) and b.endswith(pessoa) and phone_of(a) == phone_of(b)


def _anexar_reacoes(conn: sqlite3.Connection, esq: Esquema, mensagens: List[Message]) -> None:
    """Preenche Message.reactions pela tabela reactions (só a ponte nova tem)."""
    if not esq.reacoes or not mensagens:
        return
    ids = sorted({m.id for m in mensagens})
    por_id = {}
    for i in range(0, len(ids), 500):   # abaixo do limite de parâmetros do SQLite antigo (999)
        lote = ids[i:i + 500]
        for mid, chat, quem, emoji in conn.execute(
            f"SELECT message_id, chat_jid, sender, emoji FROM reactions WHERE {_in('message_id', lote)} "
            "ORDER BY timestamp, sender", lote
        ):
            if emoji:   # vazio = reação tirada (a ponte já apaga a linha; aqui é só reforço)
                por_id.setdefault(mid, []).append((chat or "", quem or "", emoji))
    for m in mensagens:
        m.reactions = [(emoji, quem) for chat, quem, emoji in por_id.get(m.id, [])
                       if _mesma_conversa(chat, m.chat_jid)]


# Última mensagem de verdade: a de maior horário e, no empate, a gravada por último (rowid).
# Antes era "messages.timestamp = chats.last_message_time": repetia a conversa quando duas
# mensagens tinham o mesmo horário e perdia a última quando os dois campos divergiam.
# Usa o índice idx_messages_chat_ts (chat_jid, timestamp), que já leva o rowid.
_JUNTA_ULTIMA = """
    LEFT JOIN messages m ON m.rowid = (
        SELECT rowid FROM messages
        WHERE chat_jid = c.jid
        ORDER BY timestamp DESC, rowid DESC
        LIMIT 1
    )
"""


def _colunas_da_ultima(esq: Esquema, incluir: bool) -> str:
    """As 6 colunas da última mensagem de _chat_da_linha; sem o JOIN, todas NULL."""
    if not incluir:
        return "NULL, NULL, NULL, NULL, NULL, NULL"   # sem o JOIN a tabela m não existe na consulta
    editada = "m.edited_at" if esq.editada else "NULL"
    apagada = "m.deleted_at" if esq.apagada else "NULL"
    return f"m.content, m.sender, m.is_from_me, m.id, {editada}, {apagada}"


def _texto_com_marcas(conteudo: Optional[str], editada, apagada) -> Optional[str]:
    if conteudo is None and not editada and not apagada:
        return None
    return f"{'[apagada] ' if apagada else ''}{conteudo or ''}{' (editada)' if editada else ''}"


def _chat_da_linha(r) -> Chat:
    """Linha de: c.jid, c.name, c.last_message_time + _colunas_da_ultima."""
    return Chat(
        jid=r[0],
        name=r[1],
        last_message_time=datetime.fromisoformat(r[2]) if r[2] else None,
        last_message=_texto_com_marcas(r[3], r[7], r[8]),
        last_sender=r[4],
        last_is_from_me=r[5],
        last_message_id=r[6],
    )


def format_message(message: Message, show_chat_info: bool = True) -> str:
    """Uma mensagem por linha, sempre com o ID (para dar para citar ao responder)."""
    output = ""

    if show_chat_info and message.chat_name:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] Chat: {message.chat_name} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "

    ident = f"Message ID: {message.id} - Chat JID: {message.chat_jid}"
    if getattr(message, 'media_type', None):
        content_prefix = f"[{message.media_type} - {ident}] "
    else:
        content_prefix = f"[{ident}] "
    apagada = "[apagada] " if getattr(message, 'deleted_at', None) else ""
    editada = " (editada)" if getattr(message, 'edited_at', None) else ""

    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        output += f"From: {sender_name}: {content_prefix}{apagada}{message.content or ''}{editada}\n"
        reacoes = getattr(message, 'reactions', None)
        if reacoes:
            output += "    reações: " + ", ".join(f"{emoji} {get_sender_name(quem)}" for emoji, quem in reacoes) + "\n"
    except Exception as e:
        _log(f"Error formatting message: {e}")
    return output

def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> str:
    output = ""
    if not messages:
        output += "No messages to display."
        return output

    for message in messages:
        output += format_message(message, show_chat_info)
    return output

def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> List[Message]:
    """Get messages matching the specified criteria with optional context."""
    limit, page = _paginacao(limit, page)
    context_before = _teto("context_before", context_before, CONTEXTO_MAXIMO)
    context_after = _teto("context_after", context_after, CONTEXTO_MAXIMO)
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        esq = esquema_do_banco(conn)

        # Build base query
        query_parts = [f"SELECT {_colunas_da_mensagem(esq)} FROM messages"]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        where_clauses = []
        params = []

        # Add filters
        if after:
            try:
                after = datetime.fromisoformat(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")

            where_clauses.append("messages.timestamp > ?")
            params.append(after)

        if before:
            try:
                before = datetime.fromisoformat(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")

            where_clauses.append("messages.timestamp < ?")
            params.append(before)

        if sender_phone_number:
            ids = sender_values(sender_phone_number)
            where_clauses.append(_in("messages.sender", ids))
            params.extend(ids)

        if chat_jid:
            where_clauses.append("messages.chat_jid = ?")
            params.append(chat_jid)

        if query:
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
            params.append(f"%{query}%")

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        # Add pagination
        offset = page * limit
        query_parts.append("ORDER BY messages.timestamp DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(query_parts), tuple(params))
        result = [_mensagem_da_linha(r) for r in cursor.fetchall()]

        if include_context and result:
            # Add context for each message
            messages_with_context = []
            for msg in result:
                context = get_message_context(msg.id, context_before, context_after)
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)

            return format_messages_list(messages_with_context, show_chat_info=True)

        _anexar_reacoes(conn, esq, result)
        # Format and display messages without context
        return format_messages_list(result, show_chat_info=True)

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific message."""
    before = _teto("before", before, LIMITE_MAXIMO)
    after = _teto("after", after, LIMITE_MAXIMO)
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        esq = esquema_do_banco(conn)
        colunas = _colunas_da_mensagem(esq)

        # Get the target message first
        cursor.execute(f"""
            SELECT {colunas}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ?
        """, (message_id,))
        msg_data = cursor.fetchone()

        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")

        target_message = _mensagem_da_linha(msg_data)
        chat, quando = msg_data[5], msg_data[0]   # chats.jid = messages.chat_jid; horário cru do banco

        # Get messages before
        cursor.execute(f"""
            SELECT {colunas}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp < ?
            ORDER BY messages.timestamp DESC
            LIMIT ?
        """, (chat, quando, before))
        before_messages = [_mensagem_da_linha(r) for r in cursor.fetchall()]

        # Get messages after
        cursor.execute(f"""
            SELECT {colunas}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp > ?
            ORDER BY messages.timestamp ASC
            LIMIT ?
        """, (chat, quando, after))
        after_messages = [_mensagem_da_linha(r) for r in cursor.fetchall()]

        _anexar_reacoes(conn, esq, [target_message, *before_messages, *after_messages])

        return MessageContext(
            message=target_message,
            before=before_messages,
            after=after_messages
        )

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    limit, page = _paginacao(limit, page)
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        esq = esquema_do_banco(conn)

        # Build base query
        query_parts = [f"""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                {_colunas_da_ultima(esq, include_last_message)}
            FROM chats c
        """]

        if include_last_message:
            query_parts.append(_JUNTA_ULTIMA)

        where_clauses = []
        params = []

        if query:
            named = jids_named(query)
            clause = "LOWER(c.name) LIKE LOWER(?) OR c.jid LIKE ?"
            params.extend([f"%{query}%", f"%{query}%"])
            if named:
                clause += " OR " + _in("c.jid", named)
                params.extend(named)
            where_clauses.append(f"({clause})")

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        # Add sorting
        order_by = "c.last_message_time DESC" if sort_by == "last_active" else "c.name"
        query_parts.append(f"ORDER BY {order_by}")

        # Add pagination
        offset = page * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(query_parts), tuple(params))
        return [_chat_da_linha(r) for r in cursor.fetchall()]

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Split query into characters to support partial matching
        search_pattern = '%' +query + '%'

        named = jids_named(query)
        named_clause = (" OR " + _in("jid", named)) if named else ""
        cursor.execute(f"""
            SELECT DISTINCT
                jid,
                name
            FROM chats
            WHERE
                (LOWER(name) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?){named_clause})
                AND jid NOT LIKE '%@g.us'
            ORDER BY name, jid
            LIMIT 50
        """, (search_pattern, search_pattern, *named))

        contacts = cursor.fetchall()

        result = []
        for contact_data in contacts:
            contact = Contact(
                phone_number=phone_of(contact_data[0]),
                name=display_chat_name(contact_data[0], contact_data[1]),
                jid=contact_data[0]
            )
            result.append(contact)

        return result

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.

    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    limit, page = _paginacao(limit, page)
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        esq = esquema_do_banco(conn)

        # Primeiro as conversas (uma linha por conversa: chats.jid é a chave), depois a última
        # mensagem de cada uma. Antes o JOIN com todas as mensagens + DISTINCT devolvia uma
        # linha por mensagem diferente, e o LIMIT cortava em conversas repetidas.
        ids, chats_of = sender_values(jid), direct_chat_jids(jid)
        cursor.execute(f"""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                {_colunas_da_ultima(esq, True)}
            FROM chats c
            {_JUNTA_ULTIMA}
            WHERE {_in("c.jid", chats_of)}
                OR c.jid IN (SELECT chat_jid FROM messages WHERE {_in("sender", ids)})
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """, (*chats_of, *ids, limit, page * limit))

        return [_chat_da_linha(r) for r in cursor.fetchall()]

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_last_interaction(jid: str) -> str:
    """Get most recent message involving the contact."""
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        esq = esquema_do_banco(conn)
        ids, chats_of = sender_values(jid), direct_chat_jids(jid)

        cursor.execute(f"""
            SELECT {_colunas_da_mensagem(esq, "m", "c")}
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE {_in("m.sender", ids)} OR {_in("c.jid", chats_of)}
            ORDER BY m.timestamp DESC, m.rowid DESC
            LIMIT 1
        """, (*ids, *chats_of))

        msg_data = cursor.fetchone()

        if not msg_data:
            return None

        message = _mensagem_da_linha(msg_data)
        _anexar_reacoes(conn, esq, [message])
        return format_message(message)

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        esq = esquema_do_banco(conn)

        # Sem a última mensagem, as colunas dela vão NULL: pedir m.content sem o JOIN dava
        # "no such column: m.content", e a conversa sumia (None).
        query = f"""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                {_colunas_da_ultima(esq, include_last_message)}
            FROM chats c
        """

        if include_last_message:
            query += _JUNTA_ULTIMA

        query += " WHERE c.jid = ?"

        cursor.execute(query, (chat_jid,))
        chat_data = cursor.fetchone()

        if not chat_data:
            return None

        return _chat_da_linha(chat_data)

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number."""
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        esq = esquema_do_banco(conn)
        chats_of = direct_chat_jids(sender_phone_number)

        cursor.execute(f"""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                {_colunas_da_ultima(esq, True)}
            FROM chats c
            {_JUNTA_ULTIMA}
            WHERE (c.jid LIKE ? OR {_in("c.jid", chats_of)}) AND c.jid NOT LIKE '%@g.us'
            ORDER BY c.last_message_time DESC
            LIMIT 1
        """, (f"%{sender_phone_number}%", *chats_of))

        chat_data = cursor.fetchone()

        if not chat_data:
            return None

        return _chat_da_linha(chat_data)

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def _enviar_pela_ponte(payload: dict) -> Tuple[bool, str]:
    """POST /send na ponte e a resposta como (sucesso, mensagem)."""
    response = None
    try:
        tempo = TEMPO_PONTE_ARQUIVO if payload.get("media_path") else TEMPO_PONTE
        response = _post_ponte("/send", payload, tempo)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        return False, f"Error: HTTP {response.status_code} - {response.text}"
    except requests.ConnectTimeout:
        return False, ERRO_SEM_CONEXAO    # nem chegou a conectar: nada saiu
    except requests.Timeout:
        return False, ERRO_INCERTO        # conectou e não respondeu: pode ter saído
    except _ERROS_DE_JSON:
        return False, f"Error parsing response: {response.text if response is not None else ''}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"


def send_message(recipient: str, message: str, reply_to_message_id: Optional[str] = None) -> Tuple[bool, str]:
    """Texto; com reply_to_message_id a ponte manda como resposta citando aquela mensagem."""
    if not recipient:
        return False, "Recipient must be provided"
    payload = {
        "recipient": recipient,
        "message": message,
    }
    if reply_to_message_id:
        payload["reply_to_message_id"] = str(reply_to_message_id)
    return _enviar_pela_ponte(payload)


def send_file(recipient: str, media_path: str, caption: Optional[str] = None) -> Tuple[bool, str]:
    """Arquivo; a legenda vai no campo "message" do /api/send (a ponte usa como legenda da mídia)."""
    if not recipient:
        return False, "Recipient must be provided"

    if not media_path:
        return False, "Media path must be provided"

    if not os.path.isfile(media_path):
        return False, f"Media file not found: {media_path}"

    payload = {
        "recipient": recipient,
        "media_path": media_path
    }
    if caption:
        payload["message"] = caption
    return _enviar_pela_ponte(payload)


def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    if not recipient:
        return False, "Recipient must be provided"

    if not media_path:
        return False, "Media path must be provided"

    if not os.path.isfile(media_path):
        return False, f"Media file not found: {media_path}"

    temporario = None   # o .ogg que este código criou: só ele é apagado, nunca o arquivo do usuário
    if not media_path.endswith(".ogg"):
        try:
            temporario = audio.convert_to_opus_ogg_temp(media_path)
        except Exception as e:
            return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"
        media_path = temporario

    try:
        return _enviar_pela_ponte({
            "recipient": recipient,
            "media_path": media_path
        })
    finally:
        if temporario:
            try:
                os.unlink(temporario)
            except OSError as e:   # ainda aberto (ex.: ponte lendo depois do tempo esgotado): fica na pasta temporária
                _log(f"Não deu para apagar o áudio temporário: {e}")

def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message

    Returns:
        The local file path if download was successful, None otherwise
    """
    response = None
    try:
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }

        response = _post_ponte("/download", payload)

        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                _log(f"Media downloaded successfully: {path}")
                return path
            else:
                _log(f"Download failed: {result.get('message', 'Unknown error')}")
                return None
        else:
            _log(f"Error: HTTP {response.status_code} - {response.text}")
            return None

    except _ERROS_DE_JSON:
        _log(f"Error parsing response: {response.text if response is not None else ''}")
        return None
    except requests.RequestException as e:
        _log(f"Request error: {str(e)}")
        return None
    except Exception as e:
        _log(f"Unexpected error: {str(e)}")
        return None
