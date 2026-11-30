# Tela do MeuWhats

Um WhatsApp Web que roda só no PC: lê a cópia que a ponte grava em
`whatsapp-bridge/store/messages.db` e responde pela própria ponte.

## Abrir

Dê dois cliques em `abrir-tela.cmd` (na pasta de cima). Ele sobe o servidor e, já no ar, abre
http://127.0.0.1:8742 no navegador. Fechar a janela preta fecha a tela.

Na mão:

```
uv --directory whatsapp-mcp-server run python ../tela/servidor.py [--abrir]
```

## O que precisa estar ligado

| Para | Precisa |
|---|---|
| Ler o que já foi copiado | só a tela |
| Ver mensagens novas chegando | a ponte (`iniciar-whatsapp.cmd` ou a tarefa agendada "MeuWhats") |
| Responder | a ponte e `envio.conf` diferente de `nenhum` |
| Ver foto, áudio, vídeo e documento | a ponte, na 1ª vez (depois fica salvo em `whatsapp-bridge/store/<conversa>/`) |
| Ver mídia antiga (mais de ~2 semanas) | a ponte e o **celular ligado com internet**: o servidor do WhatsApp já apagou, e a ponte pede ao celular para reenviar, como o WhatsApp Web |

## O que a tela mostra

- Conversas por pessoa: a mesma pessoa gravada pelo telefone e pelo ID oculto (LID) vira uma só.
- Nome com `~` na frente e avatar tracejado = **não está nos seus contatos** (é o nome que a
  própria pessoa pôs no perfil), como no app. "Número oculto" = o WhatsApp não revelou o telefone.
- "Ponte desligada ou sem internet": dá para ler o que já foi copiado, mas nada chega nem sai.
- Envio que não deu para confirmar não volta sozinho para a caixa (evita mandar duas vezes):
  confira na conversa e use "Recolocar texto" se precisar.

## Segurança

- Escuta só em `127.0.0.1:8742`; só atende pedidos com esse endereço (protege de DNS rebinding).
- Toda chamada `/api/...` (ler e enviar) exige o cabeçalho `X-MeuWhats: 1`. Leitura vinda de
  outro site (`Sec-Fetch-Site` diferente de `same-origin`) ou aberta como página/moldura é
  recusada. Enviar exige ainda origem local: um site aberto no navegador não lê nem manda
  mensagem pela tela.
- Mídia: só foto, áudio e vídeo comuns (jpeg, png, gif, webp, ogg, mp3, m4a, aac, mp4, 3gp,
  webm) abrem na tela; o resto (SVG, HTML, todo documento) vem como download. Toda mídia vem
  com `sandbox` e `nosniff`, então um arquivo recebido não roda script.
- O arquivo da mídia se chama `<24 hex do sha256 do id>_<nome limpo>` e precisa estar direto na
  pasta da conversa (caminho fora dela é recusado, mesmo vindo da ponte). O nome limpo tira
  pasta, `:`, caractere de controle e os invisíveis que disfarçam extensão (`boleto‮fdp.exe`).
- A tela não pode ser posta dentro de outra página (`frame-ancestors 'none'` e
  `X-Frame-Options: DENY`).
- Só responde a pessoas e grupos; status, canais e robôs ficam só para ler.
- Não grava nada na cópia das mensagens e não loga conteúdo.
- A tela não envia arquivo, só texto.

## Ponte (whatsapp-bridge)

- Sem internet ao ligar o PC, tenta conectar de novo sozinha (até 2 min entre tentativas).
- Deslogada, banida ou substituída por outra sessão: sai com o motivo no `whatsapp.log`.
- Uma 2ª ponte aberta recusa a porta 8741 e sai, sem roubar a sessão da 1ª.
- A API dela (`127.0.0.1:8741`) só atende chamada local em JSON e sem `Origin`: site nenhum manda
  mensagem por ela. Não envia arquivo de dentro da própria pasta (sessão, conversas, mídias).
- O log não guarda o texto das mensagens.

## Arquivos baixados antes de 30/11/2026

Eram `<id>_<nome>`. Para trazer para o nome novo (com a ponte desligada):

```
uv --directory whatsapp-mcp-server run python ../tela/migrar_nomes.py            # só mostra
uv --directory whatsapp-mcp-server run python ../tela/migrar_nomes.py --aplicar
```

## Testes

```
uv --directory whatsapp-mcp-server run python -m unittest discover -s ../tela -v
```
