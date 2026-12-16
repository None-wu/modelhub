@echo off
cd /d %~dp0
if not exist modelhub.exe (
  echo modelhub.exe 不存在，请先构建。
  pause
  exit /b 1
)
echo ModelHub 启动中：http://127.0.0.1:9400
echo 管理面板：http://127.0.0.1:9400/
start "" /min "%~dp0modelhub.exe"
