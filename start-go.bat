@echo off
setlocal

set "config=%~f1"
if not defined config set "config=%~dp0config.toml"
if "%~1"=="" if not exist "%config%" set "config=%~dp0config.example.toml"
if not exist "%config%" (
    >&2 echo Go MCP configuration not found: "%config%"
    exit /b 1
)
set "listen=%~2"
if not defined listen set "listen=127.0.0.1:8766"
set "mode="
if /i "%~3"=="-desktop" set "mode=-desktop"

set "go_exe=%REMOTE_MCP_GO_EXE%"
set "portable=%~dp0..\.tmp\remote-mcp-go-tools"
if not defined go_exe if exist "%portable%\go\bin\go.exe" (
    set "go_exe=%portable%\go\bin\go.exe"
    if not defined GOCACHE set "GOCACHE=%portable%\build-cache"
    if not defined GOMODCACHE set "GOMODCACHE=%portable%\mod-cache"
    if not defined GOPATH set "GOPATH=%portable%\gopath"
)
if not defined go_exe set "go_exe=go.exe"
"%go_exe%" version >nul 2>&1
if errorlevel 1 (
    >&2 echo Go 1.25 or newer is required. Add Go to PATH or set REMOTE_MCP_GO_EXE.
    exit /b 1
)

pushd "%~dp0"
if errorlevel 1 exit /b 1
"%go_exe%" run -mod=readonly . -config "%config%" -listen "%listen%" %mode%
set "result=%errorlevel%"
popd
exit /b %result%
