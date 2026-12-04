@echo off
rem Deixa a pasta whatsapp-bridge\store (sessao do WhatsApp, conversas e midias) legivel so pela
rem sua conta do Windows, pelo sistema e pelos administradores. Quem copia o whatsapp.db entra na
rem sua conta do WhatsApp, entao outra conta deste PC nao deve conseguir ler a pasta.
rem Rode de novo se recriar a pasta ou copiar o projeto para outro lugar. Nao precisa parar a ponte.
setlocal
set "STORE=%~dp0whatsapp-bridge\store"
if not exist "%STORE%" (
  echo A pasta "%STORE%" ainda nao existe. Rode a ponte uma vez e depois este script.
  exit /b 1
)
rem *S-1-5-18 = SISTEMA, *S-1-5-32-544 = Administradores (nomes que valem em qualquer idioma)
icacls "%STORE%" /inheritance:r /grant:r "%USERDOMAIN%\%USERNAME%:(OI)(CI)F" "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" /q
if errorlevel 1 (
  echo Falhou. Nada foi garantido.
  exit /b 1
)
icacls "%STORE%"
echo Pronto: so %USERNAME%, o sistema e os administradores leem a pasta store.
