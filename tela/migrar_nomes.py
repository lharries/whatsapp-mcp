"""Renomeia as mídias já baixadas para o nome novo: <24 hex do sha256 do id>_<nome limpo>.

Antes o nome era <id>_<nome>; no NTFS (sem diferença de maiúscula) dois ids podiam cair no
mesmo arquivo. Roda com a ponte DESLIGADA. Sem --aplicar, só mostra o que faria.
  uv --directory whatsapp-mcp-server run python ../tela/migrar_nomes.py [--aplicar]
"""
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import servidor as s  # noqa: E402


def main(aplicar: bool):
    with s.banco() as c:
        linhas = c.execute(
            "SELECT id, chat_jid, filename FROM messages WHERE media_type IS NOT NULL AND media_type != ''"
        ).fetchall()
    por_pasta = {}
    for mid, chat, nome in linhas:
        pasta = s.componente_seguro(chat)
        if pasta:
            por_pasta.setdefault(pasta, {}).setdefault(mid, nome or "")
    feitos = ja = sem_dono = conflito = falhas = 0
    for pasta in sorted(os.listdir(s.STORE)):
        caminho_pasta = os.path.join(s.STORE, pasta)
        if not os.path.isdir(caminho_pasta):
            continue
        ids = por_pasta.get(pasta, {})
        for arq in os.listdir(caminho_pasta):  # nomes exatos, com a caixa como está no disco
            if arq.startswith(".part-"):
                continue
            prefixo = arq.split("_", 1)[0]
            if len(prefixo) == 24 and all(ch in "0123456789abcdef" for ch in prefixo):
                ja += 1
                continue
            mid = prefixo if prefixo in ids else None  # comparação exata (com caixa)
            if mid is None:
                sem_dono += 1
                continue
            # O nome que a ponte e a tela procuram é o LIMPO (o do banco pode vir cru de quem mandou)
            limpo = s.nome_de_arquivo_seguro(ids[mid])
            if not limpo:
                sem_dono += 1
                continue
            destino = os.path.join(caminho_pasta, s.nome_no_disco(mid, limpo))
            # Trava: o arquivo tem de continuar direto na pasta da conversa
            if os.path.dirname(os.path.realpath(destino)) != os.path.realpath(caminho_pasta):
                sem_dono += 1
                continue
            if os.path.exists(destino):
                conflito += 1
                continue
            if aplicar:
                try:
                    os.rename(os.path.join(caminho_pasta, arq), destino)
                except OSError:
                    falhas += 1
                    continue
            feitos += 1
    print(f"{'renomeados' if aplicar else 'a renomear'}: {feitos} | já no nome novo: {ja} | "
          f"sem mensagem correspondente: {sem_dono} | destino já existia: {conflito} | falhas: {falhas}")


if __name__ == "__main__":
    main("--aplicar" in sys.argv)
