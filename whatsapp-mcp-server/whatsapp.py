import sqlite3
from datetime import datetime
from dataclasses import dataclass, field
from typing import Optional, List, Tuple
import os.path
import threading
import time
import requests
import json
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


MESSAGES_DB_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store', 'messages.db')
# Agenda que a própria bridge mantém (nome salvo e nome de perfil de quem fala nos grupos)
CONTACTS_DB_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store', 'whatsapp.db')
# 8080 é a porta do CRM local; a bridge escuta só em 127.0.0.1:8741
WHATSAPP_API_BASE_URL = "http://127.0.0.1:8741/api"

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
    name = get_contact_name(sender_jid)
    if name:
        return name
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # First try matching by exact JID
        cursor.execute("""
            SELECT name
            FROM chats
            WHERE jid = ?
            LIMIT 1
        """, (sender_jid,))

        result = cursor.fetchone()

        # If no result, try looking for the number within JIDs
        if not result:
            # Extract the phone number part if it's a JID
            if '@' in sender_jid:
                phone_part = sender_jid.split('@')[0]
            else:
                phone_part = sender_jid

            cursor.execute("""
                SELECT name
                FROM chats
                WHERE jid LIKE ?
                LIMIT 1
            """, (f"%{phone_part}%",))

            result = cursor.fetchone()

        if result and result[0] and not result[0].isdigit():
            return result[0]

        return phone_of(sender_jid)

    except sqlite3.Error as e:
        _log(f"Database error while getting sender name: {e}")
        return sender_jid
    finally:
        if 'conn' in locals():
            conn.close()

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

def display_chat_name(jid: str, stored_name: Optional[str]) -> Optional[str]:
    if jid.endswith('@g.us') or (stored_name and not stored_name.isdigit()):
        return stored_name
    return get_contact_name(jid) or phone_of(jid)

def _in(column: str, values: List[str]) -> str:
    return f"{column} IN ({','.join('?' * len(values))})"

def format_message(message: Message, show_chat_info: bool = True) -> None:
    """Print a single message with consistent formatting."""
    output = ""

    if show_chat_info and message.chat_name:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] Chat: {message.chat_name} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "

    content_prefix = ""
    if hasattr(message, 'media_type') and message.media_type:
        content_prefix = f"[{message.media_type} - Message ID: {message.id} - Chat JID: {message.chat_jid}] "

    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        output += f"From: {sender_name}: {content_prefix}{message.content}\n"
    except Exception as e:
        _log(f"Error formatting message: {e}")
    return output

def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> None:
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
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Build base query
        query_parts = ["SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type FROM messages"]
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
        messages = cursor.fetchall()

        result = []
        for msg in messages:
            message = Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            )
            result.append(message)

        if include_context and result:
            # Add context for each message
            messages_with_context = []
            for msg in result:
                context = get_message_context(msg.id, context_before, context_after)
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)

            return format_messages_list(messages_with_context, show_chat_info=True)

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
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Get the target message first
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ?
        """, (message_id,))
        msg_data = cursor.fetchone()

        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")

        target_message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8]
        )

        # Get messages before
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp < ?
            ORDER BY messages.timestamp DESC
            LIMIT ?
        """, (msg_data[7], msg_data[0], before))

        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))

        # Get messages after
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp > ?
            ORDER BY messages.timestamp ASC
            LIMIT ?
        """, (msg_data[7], msg_data[0], after))

        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))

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
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Build base query
        query_parts = ["""
            SELECT
                chats.jid,
                chats.name,
                chats.last_message_time,
                {last_columns}
            FROM chats
        """.format(last_columns=(
            "messages.content as last_message, messages.sender as last_sender, messages.is_from_me as last_is_from_me"
            if include_last_message else "NULL, NULL, NULL"  # sem o JOIN a tabela messages não existe na consulta
        ))]

        if include_last_message:
            query_parts.append("""
                LEFT JOIN messages ON chats.jid = messages.chat_jid
                AND chats.last_message_time = messages.timestamp
            """)

        where_clauses = []
        params = []

        if query:
            named = jids_named(query)
            clause = "LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ?"
            params.extend([f"%{query}%", f"%{query}%"])
            if named:
                clause += " OR " + _in("chats.jid", named)
                params.extend(named)
            where_clauses.append(f"({clause})")

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")

        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()

        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)

        return result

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
    try:
        conn = conectar(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        ids, chats_of = sender_values(jid), direct_chat_jids(jid)
        cursor.execute(f"""
            SELECT DISTINCT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            JOIN messages m ON c.jid = m.chat_jid
            WHERE {_in("m.sender", ids)} OR {_in("c.jid", chats_of)}
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """, (*ids, *chats_of, limit, page * limit))

        chats = cursor.fetchall()

        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)

        return result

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
        ids, chats_of = sender_values(jid), direct_chat_jids(jid)

        cursor.execute(f"""
            SELECT
                m.timestamp,
                m.sender,
                c.name,
                m.content,
                m.is_from_me,
                c.jid,
                m.id,
                m.media_type
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE {_in("m.sender", ids)} OR {_in("c.jid", chats_of)}
            ORDER BY m.timestamp DESC
            LIMIT 1
        """, (*ids, *chats_of))

        msg_data = cursor.fetchone()

        if not msg_data:
            return None

        message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7]
        )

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

        query = """
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
        """

        if include_last_message:
            query += """
                LEFT JOIN messages m ON c.jid = m.chat_jid
                AND c.last_message_time = m.timestamp
            """

        query += " WHERE c.jid = ?"

        cursor.execute(query, (chat_jid,))
        chat_data = cursor.fetchone()

        if not chat_data:
            return None

        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )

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
        chats_of = direct_chat_jids(sender_phone_number)

        cursor.execute(f"""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON c.jid = m.chat_jid
                AND c.last_message_time = m.timestamp
            WHERE (c.jid LIKE ? OR {_in("c.jid", chats_of)}) AND c.jid NOT LIKE '%@g.us'
            LIMIT 1
        """, (f"%{sender_phone_number}%", *chats_of))

        chat_data = cursor.fetchone()

        if not chat_data:
            return None

        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()

def send_message(recipient: str, message: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "message": message,
        }

        response = requests.post(url, json=payload)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"

    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"

        if not media_path:
            return False, "Media path must be provided"

        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }

        response = requests.post(url, json=payload)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"

    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"

        if not media_path:
            return False, "Media path must be provided"

        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"

        if not media_path.endswith(".ogg"):
            try:
                media_path = audio.convert_to_opus_ogg_temp(media_path)
            except Exception as e:
                return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }

        response = requests.post(url, json=payload)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"

    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message

    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }

        response = requests.post(url, json=payload)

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

    except requests.RequestException as e:
        _log(f"Request error: {str(e)}")
        return None
    except json.JSONDecodeError:
        _log(f"Error parsing response: {response.text}")
        return None
    except Exception as e:
        _log(f"Unexpected error: {str(e)}")
        return None
