@echo off
rem Usado pela tarefa agendada "MeuWhats" ao entrar no Windows: roda a ponte sem janela.
rem O log de cada execucao substitui o anterior (whatsapp.log, nesta pasta).
cd /d "%~dp0whatsapp-bridge"
"%~dp0whatsapp-bridge\whatsapp-bridge.exe" > "%~dp0whatsapp.log" 2>&1
