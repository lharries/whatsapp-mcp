@echo off
rem Liga a ponte com o WhatsApp. Precisa ficar aberta para as mensagens chegarem ao
rem arquivo local (whatsapp-bridge\store\messages.db). Na primeira vez mostra o QR code.
title MeuWhats - ponte com o WhatsApp
cd /d "%~dp0whatsapp-bridge"
rem caminho completo: com NoDefaultCurrentDirectoryInExePath ligado o cmd não procura na pasta atual
"%~dp0whatsapp-bridge\whatsapp-bridge.exe"
pause
