"""Exibição do esquema novo do messages.db (contrato §4 e "Exibição").

A ponte nova acrescenta messages.edited_at, messages.deleted_at e a tabela reactions; a antiga
(a que roda hoje) não tem nada disso. O MCP e a tela têm de funcionar com e sem.

Rodar:  uv --directory whatsapp-mcp-server run python -m unittest discover -s ../tela -v
"""
import os
import sqlite3
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import servidor  # noqa: E402
import whatsapp as wa  # noqa: E402
from test_servidor import Base, TEL, LID, JID_TEL, JID_LID, GRUPO, TEL_MARIA, LID_MARIA, JID_ANA  # noqa: E402


def esquema_novo(db: str, colunas=True, reacoes=True):
    """O que a ponte nova faz no banco (ALTER TABLE e CREATE TABLE)."""
    with sqlite3.connect(db) as c:
        if colunas:
            c.execute("ALTER TABLE messages ADD COLUMN edited_at TIMESTAMP NULL")
            c.execute("ALTER TABLE messages ADD COLUMN deleted_at TIMESTAMP NULL")
        if reacoes:
            c.execute("""CREATE TABLE reactions (message_id TEXT, chat_jid TEXT, sender TEXT, emoji TEXT,
                         timestamp TIMESTAMP, PRIMARY KEY (message_id, chat_jid, sender))""")
    c.close()


class BaseEsquema(Base):
    def executar(self, sql, params=()):
        with sqlite3.connect(servidor.MENSAGENS_DB) as c:
            c.execute(sql, params)
        c.close()

    def preparar(self):
        """a1 editada, a3 apagada; reações em a1 (Ana) e em l1 (João, gravada pelo telefone)."""
        esquema_novo(servidor.MENSAGENS_DB)
        self.executar("UPDATE messages SET edited_at = '2026-11-01 08:05:00-03:00' WHERE id = 'a1'")
        self.executar("UPDATE messages SET deleted_at = '2026-11-01 08:06:00-03:00' WHERE id = 'a3'")
        for linha in [
            ("a1", JID_ANA, f"{TEL}@s.whatsapp.net", "👍", "2026-11-01 08:10:00-03:00"),
            ("a1", JID_ANA, f"{LID_MARIA}@lid", "❤️", "2026-11-01 08:11:00-03:00"),
            ("a1", JID_ANA, "5521900001111@s.whatsapp.net", "", "2026-11-01 08:12:00-03:00"),   # tirada
            ("a1", "outra@g.us", TEL, "😂", "2026-11-01 08:13:00-03:00"),                      # outro chat
            # reação gravada na conversa pelo telefone, mensagem gravada pelo LID: mesma pessoa
            ("l1", JID_TEL, f"{TEL_MARIA}@s.whatsapp.net", "🙏", "2026-11-26 21:05:00-03:00"),
        ]:
            self.executar("INSERT INTO reactions VALUES (?, ?, ?, ?, ?)", linha)


class TestEsquemaDetectado(BaseEsquema):
    def test_ponte_antiga(self):
        with wa.conectar(servidor.MENSAGENS_DB) as c:
            self.assertEqual(wa.esquema_do_banco(c), wa.Esquema(False, False, False))
        c.close()

    def test_ponte_nova(self):
        esquema_novo(servidor.MENSAGENS_DB)
        with wa.conectar(servidor.MENSAGENS_DB) as c:
            self.assertEqual(wa.esquema_do_banco(c), wa.Esquema(True, True, True))
        c.close()

    def test_so_parte(self):
        esquema_novo(servidor.MENSAGENS_DB, colunas=False)
        with wa.conectar(servidor.MENSAGENS_DB) as c:
            self.assertEqual(wa.esquema_do_banco(c), wa.Esquema(False, False, True))
        c.close()


class TestMcpEsquemaNovo(BaseEsquema):
    def test_ponte_antiga_sem_marcas(self):
        texto = wa.list_messages(chat_jid=JID_ANA, include_context=False)
        self.assertNotIn("(editada)", texto)
        self.assertNotIn("[apagada]", texto)
        self.assertNotIn("reações", texto)
        self.assertIn("reunião amanhã", texto)

    def test_editada_apagada_e_reacoes(self):
        self.preparar()
        texto = wa.list_messages(chat_jid=JID_ANA, include_context=False)
        linhas = texto.splitlines()
        a1 = linhas.index(next(l for l in linhas if "Message ID: a1" in l))
        self.assertTrue(linhas[a1].endswith("reunião amanhã (editada)"), linhas[a1])
        self.assertEqual(linhas[a1 + 1], f"    reações: 👍 João Silva, ❤️ ~ Maria ({TEL_MARIA})")
        a3 = next(l for l in linhas if "Message ID: a3" in l)
        self.assertIn(f"[audio - Message ID: a3 - Chat JID: {JID_ANA}] [apagada] ", a3)
        self.assertNotIn("😂", texto)          # reação de outro chat
        self.assertEqual(texto.count("reações:"), 1)

    def test_reacao_pela_outra_forma_da_pessoa(self):
        self.preparar()
        texto = wa.list_messages(chat_jid=JID_LID, include_context=False)
        self.assertIn(f"    reações: 🙏 ~ Maria ({TEL_MARIA})", texto)

    def test_contexto_e_ultima_interacao(self):
        self.preparar()
        ctx = wa.get_message_context("a3", before=2, after=2)
        self.assertTrue(ctx.message.deleted_at)
        a1 = next(m for m in ctx.after if m.id == "a1")
        self.assertEqual([e for e, _ in a1.reactions], ["👍", "❤️"])
        self.assertIn("(editada)", wa.get_last_interaction(JID_ANA))
        texto = wa.list_messages(chat_jid=JID_ANA, limit=1, context_before=2, context_after=0)
        self.assertIn("reações: 👍", texto)

    def test_ultima_mensagem_da_conversa_com_marcas(self):
        self.preparar()
        self.assertEqual(wa.get_chat(JID_ANA).last_message, "reunião amanhã (editada)")
        self.executar("UPDATE messages SET deleted_at = '2026-11-02 00:00:00-03:00' WHERE id = 'a1'")
        chat = next(c for c in wa.list_chats(limit=50) if c.jid == JID_ANA)
        self.assertEqual(chat.last_message, "[apagada] reunião amanhã (editada)")
        self.assertEqual(wa.get_contact_chats(JID_ANA)[0].last_message, "[apagada] reunião amanhã (editada)")


class TestTelaEsquemaNovo(BaseEsquema):
    def test_ponte_antiga(self):
        for m in servidor.mensagens(f"p:{TEL_ANA_CHAVE}"):
            self.assertIs(m["editada"], False)
            self.assertIs(m["apagada"], False)
            self.assertEqual(m["reacoes"], [])

    def test_ponte_nova(self):
        self.preparar()
        por_id = {m["id"]: m for m in servidor.mensagens(f"p:{TEL_ANA_CHAVE}")}
        self.assertIs(por_id["a1"]["editada"], True)
        self.assertIs(por_id["a1"]["apagada"], False)
        self.assertEqual(por_id["a1"]["reacoes"], [{"emoji": "👍", "autor": "João Silva"},
                                                    {"emoji": "❤️", "autor": "~ Maria"}])
        self.assertIs(por_id["a3"]["apagada"], True)
        self.assertEqual(por_id["a2"]["reacoes"], [])

    def test_reacao_pela_outra_forma_da_pessoa(self):
        self.preparar()
        por_id = {m["id"]: m for m in servidor.mensagens(f"p:{TEL}")}
        self.assertEqual(por_id["l1"]["reacoes"], [{"emoji": "🙏", "autor": "~ Maria"}])

    def test_polling_e_busca(self):
        self.preparar()
        novas = servidor.mensagens(f"p:{TEL_ANA_CHAVE}", desde=0)
        self.assertTrue(next(m for m in novas if m["id"] == "a1")["editada"])
        achadas = servidor.busca("reunião")
        self.assertEqual(len(achadas), 1)
        self.assertTrue(achadas[0]["editada"])
        self.assertEqual(len(achadas[0]["reacoes"]), 2)

    def test_tela_mostra_rotulo_e_reacoes(self):
        with open(os.path.join(servidor.AQUI, "index.html"), encoding="utf-8") as f:
            html = f.read()
        self.assertIn("m.editada === true", html)
        self.assertIn("m.apagada === true", html)
        self.assertIn("class: 'reacoes'", html)
        self.assertNotRegex(html.split("<script>", 1)[1], r"\.(innerHTML|outerHTML)\s*=|insertAdjacentHTML")


TEL_ANA_CHAVE = JID_ANA.split("@")[0]


if __name__ == "__main__":
    unittest.main()
