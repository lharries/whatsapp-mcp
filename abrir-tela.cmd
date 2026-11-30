@echo off
rem Abre a tela do MeuWhats (http://127.0.0.1:8742) e deixa o servidor da tela nesta janela.
rem A tela lê a cópia local das mensagens; responder precisa da ponte ligada (iniciar-whatsapp.cmd).
title MeuWhats - tela
cd /d "%~dp0"
uv --directory "%~dp0whatsapp-mcp-server" run python "%~dp0tela\servidor.py" --abrir
pause
