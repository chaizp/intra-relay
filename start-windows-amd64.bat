@echo off
REM Set GATEWAY_ADMIN_TOKEN before running in production.
cd /d "%~dp0"
intra-relay-windows-amd64.exe --listen :8080 --data .\gateway-data.json
pause
