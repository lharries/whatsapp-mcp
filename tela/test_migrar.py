"""Testes do migrar_nomes.py, em pasta temporária (nunca no store de verdade)."""
import contextlib
import io
import os
import sqlite3
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import migrar_nomes  # noqa: E402
import servidor  # noqa: E402

CHAT = "5521988887777@s.whatsapp.net"


class TestMigrar(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.store = os.path.realpath(self.tmp.name)
        self.pasta = os.path.join(self.store, servidor.componente_seguro(CHAT))
        os.makedirs(self.pasta)
        db = os.path.join(self.store, "messages.db")
        with sqlite3.connect(db) as c:
            c.execute("CREATE TABLE messages (id TEXT, chat_jid TEXT, media_type TEXT, filename TEXT)")
            c.executemany("INSERT INTO messages VALUES (?, ?, ?, ?)", [
                ("A1", CHAT, "document", " relatorio.pdf"),           # espaço na frente: o limpo não tem
                ("A2", CHAT, "document", "nota‎.pdf"),           # caractere invisível (Cf)
                ("A3", CHAT, "document", "x\\..\\..\\..\\fora.py"),   # tentativa de sair da pasta
                ("A4", CHAT, "image", "image_1.jpg"),
            ])
        c.close()
        self.antigos = {"STORE": servidor.STORE, "MENSAGENS_DB": servidor.MENSAGENS_DB}
        servidor.STORE, servidor.MENSAGENS_DB = self.store, db
        for nome in ("A1_ relatorio.pdf", "A2_nota‎.pdf", "A3_fora.py", "A4_image_1.jpg"):
            with open(os.path.join(self.pasta, nome), "wb") as f:
                f.write(nome.encode("utf-8"))

    def tearDown(self):
        servidor.STORE = self.antigos["STORE"]
        servidor.MENSAGENS_DB = self.antigos["MENSAGENS_DB"]
        self.tmp.cleanup()

    def rodar(self, aplicar):
        saida = io.StringIO()
        with contextlib.redirect_stdout(saida):
            migrar_nomes.main(aplicar)
        return saida.getvalue()

    def test_simulacao_nao_mexe(self):
        antes = sorted(os.listdir(self.pasta))
        self.assertIn("a renomear: 4", self.rodar(False))
        self.assertEqual(sorted(os.listdir(self.pasta)), antes)

    def test_aplica_com_o_nome_limpo_e_sem_sair_da_pasta(self):
        self.rodar(True)
        esperados = {servidor.nome_no_disco(mid, servidor.nome_de_arquivo_seguro(nome))
                     for mid, nome in [("A1", " relatorio.pdf"), ("A2", "nota‎.pdf"),
                                       ("A3", "x\\..\\..\\..\\fora.py"), ("A4", "image_1.jpg")]}
        self.assertEqual(set(os.listdir(self.pasta)), esperados)
        self.assertIn(servidor.prefixo_do_id("A1") + "_relatorio.pdf", esperados)
        self.assertIn(servidor.prefixo_do_id("A3") + "_fora.py", esperados)
        # nada foi parar fora da pasta da conversa
        soltos = [n for n in os.listdir(self.store) if n not in ("messages.db", os.path.basename(self.pasta))]
        self.assertEqual(soltos, [])
        self.assertIn("já no nome novo: 4", self.rodar(False))


if __name__ == "__main__":
    unittest.main()
