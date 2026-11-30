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
- Fala com a ponte levando o token dela (ver "Proteções da ponte nova"); com a ponte antiga, sem.

## Ponte (whatsapp-bridge)

- Sem internet ao ligar o PC, tenta conectar de novo sozinha (até 2 min entre tentativas).
- Deslogada, banida ou substituída por outra sessão: sai com o motivo no `whatsapp.log`.
- Uma 2ª ponte aberta recusa a porta 8741 e sai, sem roubar a sessão da 1ª.
- A API dela (`127.0.0.1:8741`) só atende chamada local em JSON e sem `Origin`: site nenhum manda
  mensagem por ela. Não envia arquivo de dentro da própria pasta (sessão, conversas, mídias).
- O log não guarda o texto das mensagens.

## Proteções da ponte nova (a partir de 30/11/2026)

Nada aqui precisa ser configurado: com a ponte antiga tudo continua funcionando como antes.

- **Token da API.** Na 1ª partida a ponte nova cria sozinha o arquivo `whatsapp-bridge/store/api_token`
  (uma senha aleatória). Daí em diante, toda chamada à API dela (`127.0.0.1:8741/api/...`) precisa
  dessa senha; quem não lê o arquivo (outro programa do PC rodando em outra conta) não manda nem baixa
  nada. O servidor MCP e esta tela leem o arquivo sozinhos, sem você fazer nada. Se a ponte gerar
  outro, eles releem na hora. Para usar um token seu, defina `WHATSAPP_BRIDGE_TOKEN` (ele ganha do
  arquivo) na ponte, no MCP e na tela. Não mande esse arquivo para ninguém.
- **`destinos.conf` (opcional).** Arquivo na pasta de cima, ao lado do `envio.conf`. Sem ele, ou só com
  comentários, qualquer pessoa ou grupo pode receber (como hoje). Com pelo menos uma linha, a ponte só
  envia para quem está nele e recusa o resto ("destino fora de destinos.conf"), venha o pedido do
  Claude, desta tela ou de outro programa. É lido a cada envio: não precisa reiniciar nada.
  Uma entrada por linha; `#` começa um comentário:

  ```
  # eu mesmo e a família
  5521988887777
  +55 (21) 97777-6666
  120363000000000001@g.us      # grupo: o JID inteiro (aparece no list_chats do MCP)
  ```

  Telefone com o país (pode ter `+`, espaço, traço e parênteses), JID de pessoa ou de grupo. A ponte
  compara também pelo ID oculto (LID) da pessoa, quando sabe de quem é. Linha que ela não entende não
  libera ninguém (por segurança, um erro de digitação não abre a lista).
- **Parear pelo número, sem QR.** Só na 1ª vez (ou depois de sair da conta): antes de abrir a ponte,
  defina `WA_PAIR_PHONE` com o seu número só com dígitos e o país (ex.: `set WA_PAIR_PHONE=5521988887777`
  e depois `iniciar-whatsapp.cmd`, na mesma janela). A ponte mostra um código de 8 caracteres; no
  celular, WhatsApp > Aparelhos conectados > Conectar aparelho > Conectar com número de telefone.
  O código vale uns 2 a 3 minutos. Faça isso com a tarefa "MeuWhats" parada e pela janela do
  `iniciar-whatsapp.cmd`: o `iniciar-oculto.cmd` joga tudo o que a ponte escreve no `whatsapp.log`,
  e o código iria parar lá.
- **`proteger-store.cmd`** (na pasta de cima): deixa a pasta `store` legível só pela sua conta do
  Windows. Quem copia o `whatsapp.db` entra na sua conta do WhatsApp; rode uma vez (e de novo se
  copiar o projeto para outro lugar).

### O que aparece de novo com a ponte nova

- Mensagem editada ganha o rótulo "editada" no balão; apagada para todos ganha "apagada" e o texto
  fica apagadinho (a cópia guarda o que estava escrito). Reações aparecem embaixo do texto, com quem
  reagiu. Numa conversa aberta, edição e reação novas aparecem ao reabrir a conversa.
- No Claude (MCP): toda mensagem listada mostra o `Message ID`, para ele poder responder citando
  (`send_message` com `reply_to_message_id`); `(editada)` depois do texto, `[apagada]` antes, e uma
  linha `reações:`. `send_file` aceita legenda (`caption`).
- Com a ponte antiga, o `reply_to_message_id` é ignorado por ela: a mensagem sai sem a citação.

## Servidor MCP (o que o Claude usa)

- Listagens com teto: `limit` até 200 (acima disso vale 200), `page` e `limit` negativos são
  recusados; contexto do `list_messages` até 20 antes e 20 depois.
- Toda chamada à ponte tem limite de tempo (5 s para conectar, 5 min para responder). Envio que passou
  do tempo diz que **pode ter saído**: confira na conversa antes de repetir.
- O áudio convertido para enviar (`send_audio_message`) é apagado depois do envio; o seu arquivo
  original nunca é tocado.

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
