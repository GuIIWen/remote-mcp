@echo off
setlocal

set "config="
if not "%~1"=="" set "config=%~f1"
if not defined config set "config=%~dp0config.toml"
if "%~1"=="" if not exist "%config%" set "config=%~dp0config.example.toml"
if not exist "%config%" (
    >&2 echo Go MCP configuration not found: "%config%"
    exit /b 1
)
set "listen=%~2"
set "listen_args="
if defined listen set "listen_args=-listen "%listen%""

set "extra="
if not "%~3"=="" set "extra=%extra% %3"
if not "%~4"=="" set "extra=%extra% %4"
if not "%~5"=="" set "extra=%extra% %5"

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

set "build_dir=%~dp0.build"
if not exist "%build_dir%" mkdir "%build_dir%"
for %%F in ("%build_dir%\remote-mcp-desktop-*.exe") do del /f /q "%%~fF" >nul 2>&1

set "target=%build_dir%\remote-mcp-desktop.exe"
set "stage=%build_dir%\remote-mcp-desktop-%RANDOM%-%RANDOM%.exe"

pushd "%~dp0"
if errorlevel 1 exit /b 1
echo [Remote MCP] Building desktop app, please wait...
"%go_exe%" build -mod=readonly -trimpath -ldflags "-H=windowsgui" -o "%stage%" .
if errorlevel 1 (
    >&2 echo [Remote MCP] Build failed.
    del /f /q "%stage%" >nul 2>&1
    popd
    exit /b 1
)
popd

move /y "%stage%" "%target%" >nul 2>&1
if errorlevel 1 (
    set "launch_exe=%stage%"
) else (
    set "launch_exe=%target%"
)

echo [Remote MCP] Build complete. Launching desktop app...
start "" "%launch_exe%" -desktop -config "%config%" %listen_args%%extra%
exit /b 0
