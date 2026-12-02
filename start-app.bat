@echo off
setlocal
call "%~dp0start-go.bat" "%~1" "%~2" -desktop
exit /b %errorlevel%
