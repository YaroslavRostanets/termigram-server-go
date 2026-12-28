@echo off
:: Regenerates pb\ from ..\termigram-server\schema, the source of truth for the protocol.
setlocal
cd /d "%~dp0..\termigram-server\schema"
C:\protoc\bin\protoc.exe -I . --go_out="%~dp0pb" --go_opt=paths=source_relative auth.proto messages.proto chat.proto contact.proto profile.proto secret.proto
