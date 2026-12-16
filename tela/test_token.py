"""Token da API da ponte (contrato §1) no MCP (whatsapp.py) e na tela (servidor.py).

A ponte falsa da Base faz o papel da ponte nova quando PonteFalsa.token tem valor (401 sem o
cabeçalho certo) e da ponte antiga quando é None. O arquivo de token fica na pasta temporária.

Rodar:  uv --directory whatsapp-mcp-server run python -m unittest discover -s ../tela -v
"""
import os
import sys
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import servidor  # noqa: E402
import whatsapp as wa  # noqa: E402
from test_servidor import Base, PonteFalsa, TEL  # noqa: E402

TOKEN = "a1" * 32
OUTRO = "b2" * 32


class BaseToken(Base):
    def setUp(self):
        super().setUp()
        PonteFalsa.respostas["/send"] = (200, {"success": True, "message": "Message sent"})
        PonteFalsa.respostas["/status"] = (200, {"conectado": True})

    def gravar_token(self, valor: str):
        with open(wa.API_TOKEN_PATH, "w", encoding="utf-8") as f:
            f.write(valor)


class TestLerToken(BaseToken):
    def test_sem_arquivo_e_ponte_antiga(self):
        self.assertIsNone(wa.token_da_ponte())
        self.assertEqual(wa.cabecalho_da_ponte(None), {})

    def test_arquivo_com_quebra_de_linha(self):
        self.gravar_token(TOKEN + "\r\n")
        self.assertEqual(wa.token_da_ponte(), TOKEN)
        self.assertEqual(wa.cabecalho_da_ponte(TOKEN), {"Authorization": f"Bearer {TOKEN}"})

    def test_variavel_de_ambiente_ganha_do_arquivo(self):
        self.gravar_token(TOKEN)
        with mock.patch.dict(os.environ, {"WHATSAPP_BRIDGE_TOKEN": OUTRO}):
            self.assertEqual(wa.token_da_ponte(reler=True), OUTRO)

    def test_arquivo_vazio_ou_estranho_vale_sem_token(self):
        with mock.patch.object(wa, "_log") as log:
            for valor in ("", "   \n", "com espaço no meio", "quebra\nno meio", "ç" * 10):
                self.gravar_token(valor)
                self.assertIsNone(wa.token_da_ponte(reler=True), repr(valor))
        self.assertEqual(log.call_count, 3)   # os 3 estranhos avisam, sem o valor
        self.assertNotIn("espaço", str(log.call_args_list))

    def test_guardado_ate_reler(self):
        self.gravar_token(TOKEN)
        self.assertEqual(wa.token_da_ponte(), TOKEN)
        self.gravar_token(OUTRO)
        self.assertEqual(wa.token_da_ponte(), TOKEN)
        self.assertEqual(wa.token_da_ponte(reler=True), OUTRO)


class TestTokenNoMcp(BaseToken):
    def test_ponte_antiga_vai_sem_cabecalho(self):
        self.assertEqual(wa.send_message(TEL, "oi"), (True, "Message sent"))
        self.assertEqual(PonteFalsa.autorizacoes, [None])

    def test_ponte_nova_vai_com_o_token(self):
        PonteFalsa.token = TOKEN
        self.gravar_token(TOKEN)
        self.assertEqual(wa.send_message(TEL, "oi"), (True, "Message sent"))
        self.assertEqual(PonteFalsa.autorizacoes, [f"Bearer {TOKEN}"])

    def test_401_rele_o_arquivo_e_tenta_uma_vez(self):
        self.gravar_token(TOKEN)
        self.assertEqual(wa.token_da_ponte(), TOKEN)      # guardado
        PonteFalsa.token = OUTRO                         # a ponte gerou outro
        self.gravar_token(OUTRO)
        self.assertEqual(wa.send_message(TEL, "oi"), (True, "Message sent"))
        self.assertEqual(PonteFalsa.autorizacoes, [f"Bearer {TOKEN}", f"Bearer {OUTRO}"])
        self.assertEqual(len([c for c, _ in PonteFalsa.chamadas if c == "/send"]), 2)

    def test_401_com_o_mesmo_token_nao_repete(self):
        PonteFalsa.token = OUTRO
        self.gravar_token(TOKEN)
        ok, msg = wa.send_message(TEL, "oi")
        self.assertFalse(ok)
        self.assertIn("401", msg)
        self.assertEqual(len(PonteFalsa.chamadas), 1)
        self.assertNotIn(TOKEN, msg)

    def test_ponte_nova_sem_arquivo_ainda(self):
        # Ponte nova recém-trocada: o MCP leu "sem token" antes de o arquivo existir.
        PonteFalsa.token = TOKEN
        self.assertIsNone(wa.token_da_ponte())
        self.gravar_token(TOKEN)
        self.assertTrue(wa.send_message(TEL, "oi")[0])
        self.assertEqual(PonteFalsa.autorizacoes, [None, f"Bearer {TOKEN}"])

    def test_download_tambem_leva_o_token(self):
        PonteFalsa.token = TOKEN
        self.gravar_token(TOKEN)
        PonteFalsa.respostas["/download"] = (200, {"success": True, "path": "C:/x/y.jpg"})
        self.assertEqual(wa.download_media("m1", "x@s.whatsapp.net"), "C:/x/y.jpg")
        self.assertEqual(PonteFalsa.autorizacoes, [f"Bearer {TOKEN}"])

    def test_token_nao_vai_para_o_log(self):
        PonteFalsa.token = OUTRO
        self.gravar_token(TOKEN)
        with mock.patch.object(wa, "_log") as log:
            wa.download_media("m1", "x@s.whatsapp.net")
        self.assertTrue(log.called)
        self.assertNotIn(TOKEN, " ".join(str(c) for c in log.call_args_list))


class TestTokenNaTela(BaseToken):
    def test_ponte_antiga_vai_sem_cabecalho(self):
        status, _ = servidor.chamar_ponte("/send", {"recipient": TEL, "message": "oi"})
        self.assertEqual(status, 200)
        self.assertEqual(PonteFalsa.autorizacoes, [None])

    def test_ponte_nova_vai_com_o_token(self):
        PonteFalsa.token = TOKEN
        self.gravar_token(TOKEN)
        self.assertEqual(servidor.enviar(f"p:{TEL}", "oi"), (200, {"ok": True, "erro": None}))
        self.assertEqual(PonteFalsa.autorizacoes, [f"Bearer {TOKEN}"])

    def test_401_rele_o_arquivo_e_tenta_uma_vez(self):
        self.gravar_token(TOKEN)
        wa.token_da_ponte()
        PonteFalsa.token = OUTRO
        self.gravar_token(OUTRO)
        status, _ = servidor.chamar_ponte("/send", {"recipient": TEL, "message": "oi"})
        self.assertEqual(status, 200)
        self.assertEqual(PonteFalsa.autorizacoes, [f"Bearer {TOKEN}", f"Bearer {OUTRO}"])

    def test_401_com_o_mesmo_token_nao_repete_e_nao_envia(self):
        PonteFalsa.token = OUTRO
        self.gravar_token(TOKEN)
        status, resposta = servidor.enviar(f"p:{TEL}", "oi")
        self.assertEqual(status, 502)
        self.assertFalse(resposta["ok"])
        self.assertEqual(len(PonteFalsa.chamadas), 1)

    def test_status_da_ponte_com_token(self):
        PonteFalsa.token = TOKEN
        self.gravar_token(TOKEN)
        from test_servidor import PONTE_LIGADA_ORIGINAL
        self.assertTrue(PONTE_LIGADA_ORIGINAL())
        self.assertEqual(PonteFalsa.autorizacoes, [f"Bearer {TOKEN}"])


if __name__ == "__main__":
    unittest.main()
