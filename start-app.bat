@echo off
setlocal EnableExtensions

set "config="
set "first_run_args="
if not "%~1"=="" set "config=%~f1"
if not defined config set "config=%~dp0config.toml"
if "%~1"=="" if not exist "%config%" (
    if not exist "%~dp0config.example.toml" (
        >&2 echo [Remote MCP] Go MCP configuration not found: "%config%"
        goto :fail
    )
    echo [Remote MCP] First launch: config.toml not found; opening desktop app with config.example.toml as read-only template.
    set "first_run_args=-autostart=false "
)
if not "%~1"=="" if not exist "%config%" (
    >&2 echo [Remote MCP] Go MCP configuration not found: "%config%"
    goto :fail
)

set "listen=%~2"
set "listen_args="
if defined listen set "listen_args=-listen "%listen%""

set "extra="
if not "%~3"=="" set "extra=%extra% %3"
if not "%~4"=="" set "extra=%extra% %4"
if not "%~5"=="" set "extra=%extra% %5"

set "go_exe="
set "go_ver="
set "min_major=1"
set "min_minor=25"

if defined REMOTE_MCP_GO_EXE (
    call :check_go "%REMOTE_MCP_GO_EXE%"
    if not errorlevel 1 goto :go_ready
    >&2 echo [Remote MCP] REMOTE_MCP_GO_EXE is set to "%REMOTE_MCP_GO_EXE%", but Go %min_major%.%min_minor%+ was not found there.
    goto :fail
)

set "portable=%~dp0..\.tmp\remote-mcp-go-tools"
if exist "%portable%\go\bin\go.exe" (
    call :check_go "%portable%\go\bin\go.exe"
    if not errorlevel 1 (
        if not defined GOCACHE set "GOCACHE=%portable%\build-cache"
        if not defined GOMODCACHE set "GOMODCACHE=%portable%\mod-cache"
        if not defined GOPATH set "GOPATH=%portable%\gopath"
        goto :go_ready
    )
)

for /f "delims=" %%G in ('where go.exe 2^>nul') do (
    if not defined go_exe call :check_go "%%~fG"
)
if defined go_exe goto :go_ready

if exist "%USERPROFILE%\sdk" (
    for /f "delims=" %%D in ('dir /b /ad /o-n "%USERPROFILE%\sdk\go*" 2^>nul') do (
        if not defined go_exe if exist "%USERPROFILE%\sdk\%%D\bin\go.exe" call :check_go "%USERPROFILE%\sdk\%%D\bin\go.exe"
    )
)
if defined go_exe goto :go_ready

>&2 echo [Remote MCP] Go %min_major%.%min_minor% or newer is required.
>&2 echo [Remote MCP] Add Go %min_major%.%min_minor%+ to PATH or set REMOTE_MCP_GO_EXE.
for /f "delims=" %%V in ('go.exe version 2^>nul') do >&2 echo [Remote MCP] Found on PATH: %%V
goto :fail

:go_ready
echo [Remote MCP] Using %go_ver% (%go_exe%)

set "build_dir=%~dp0.build"
if not exist "%build_dir%" mkdir "%build_dir%"
for %%F in ("%build_dir%\remote-mcp-desktop-*.exe") do del /f /q "%%~fF" >nul 2>&1

set "target=%build_dir%\remote-mcp-desktop.exe"
set "stage=%build_dir%\remote-mcp-desktop-%RANDOM%-%RANDOM%.exe"

pushd "%~dp0"
if errorlevel 1 (
    >&2 echo [Remote MCP] Failed to enter directory: "%~dp0"
    goto :fail
)
echo [Remote MCP] Building desktop app, please wait...
"%go_exe%" build -mod=readonly -trimpath -ldflags "-H=windowsgui" -o "%stage%" .
if errorlevel 1 (
    >&2 echo [Remote MCP] Build failed.
    del /f /q "%stage%" >nul 2>&1
    popd
    goto :fail
)
popd

move /y "%stage%" "%target%" >nul 2>&1
if errorlevel 1 (
    set "launch_exe=%stage%"
) else (
    set "launch_exe=%target%"
)

echo [Remote MCP] Build complete. Launching desktop app...
start "" "%launch_exe%" -desktop -config "%config%" %first_run_args%%listen_args%%extra%
if errorlevel 1 (
    >&2 echo [Remote MCP] Failed to launch: "%launch_exe%"
    goto :fail
)
exit /b 0

:check_go
set "_cand=%~1"
set "_ver="
for /f "delims=" %%V in ('""%_cand%" version 2>nul"') do set "_ver=%%V"
if not defined _ver exit /b 1
set "_tok="
for /f "tokens=3" %%T in ("%_ver%") do set "_tok=%%T"
if not defined _tok exit /b 1
if /i not "%_tok:~0,2%"=="go" exit /b 1
set "_num=%_tok:~2%"
set "_maj="
set "_min="
for /f "tokens=1,2 delims=.rcbetaalpha-" %%A in ("%_num%") do (
    set "_maj=%%A"
    set "_min=%%B"
)
if not defined _maj exit /b 1
if not defined _min set "_min=0"
set /a "_maj_n=_maj" 2>nul
set /a "_min_n=_min" 2>nul
if %_maj_n% LSS %min_major% exit /b 1
if %_maj_n% EQU %min_major% if %_min_n% LSS %min_minor% exit /b 1
set "go_exe=%_cand%"
set "go_ver=%_ver%"
exit /b 0

:fail
echo.
if /i not "%REMOTE_MCP_NO_PAUSE%"=="1" pause
exit /b 1
