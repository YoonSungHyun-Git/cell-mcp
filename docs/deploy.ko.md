# cell-mcp를 서비스로 실행하기

[English](deploy.md) | 한국어

상주 게이트웨이는 컴퓨터마다 하나 띄워 두고, 모든 MCP 클라이언트가 `http://127.0.0.1:8080/mcp`로 연결합니다. 이 문서는 부팅이나 로그인 때 자동으로 실행하는 방법과 업그레이드 방법을 설명합니다.

예시는 다음을 가정합니다.

- 실행 파일: `/usr/local/bin/cell-mcp`(Linux/macOS), `%USERPROFILE%\go\bin\cell-mcp.exe`(Windows, `go install` 기준)
- 설정 파일: `~/.cell-mcp/cell.yaml`, `upstream.auth_token` 설정됨
- `-watch` 사용: 설정의 `servers:` 변경은 재시작 없이 반영됩니다.

cell-mcp는 `SIGINT`/`SIGTERM`(Windows는 Ctrl-C)을 받으면 다운스트림 서버를 정리하고 스필 파일을 지운 뒤 종료합니다.

## Linux (systemd, 사용자 단위)

`~/.config/systemd/user/cell-mcp.service`:

```ini
[Unit]
Description=cell-mcp gateway
After=network-online.target

[Service]
ExecStart=/usr/local/bin/cell-mcp -config %h/.cell-mcp/cell.yaml -watch
Restart=on-failure
RestartSec=5
# 비밀값은 유닛 파일 대신 이 파일에 CELL_AUTH_TOKEN=... 으로 둡니다(chmod 600).
EnvironmentFile=-%h/.cell-mcp/env

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload
systemctl --user enable --now cell-mcp
journalctl --user -u cell-mcp -f
# 로그아웃 후에도 계속 실행하려면:
loginctl enable-linger "$USER"
```

## macOS (launchd)

`~/Library/LaunchAgents/io.github.cell-mcp.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>io.github.cell-mcp</string>
  <key>ProgramArguments</key>
  <array>
    <string>/usr/local/bin/cell-mcp</string>
    <string>-config</string><string>/Users/YOU/.cell-mcp/cell.yaml</string>
    <string>-watch</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>/Users/YOU/.cell-mcp/cell-mcp.log</string>
</dict>
</plist>
```

```bash
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/io.github.cell-mcp.plist
launchctl kickstart -k gui/$(id -u)/io.github.cell-mcp   # 재시작
```

## Windows (작업 스케줄러, 로그인 시 실행)

cell-mcp는 Windows 서비스가 아니라 콘솔 프로그램입니다. 작업 스케줄러로 로그인할 때 실행합니다(PowerShell).

```powershell
$exe = "$env:USERPROFILE\go\bin\cell-mcp.exe"
$action = New-ScheduledTaskAction -Execute $exe -Argument "-config `"$env:USERPROFILE\.cell-mcp\cell.yaml`" -watch"
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$settings = New-ScheduledTaskSettingsSet -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit 0
Register-ScheduledTask -TaskName "cell-mcp" -Action $action -Trigger $trigger -Settings $settings
Start-ScheduledTask -TaskName "cell-mcp"
```

멈출 때는 `Stop-ScheduledTask -TaskName cell-mcp`를 씁니다. 로그인 전부터 진짜 서비스로 돌리려면 NSSM이나 WinSW 같은 서비스 관리자로 감쌉니다.

## Docker

```bash
docker run -d --name cell-mcp --restart unless-stopped -p 127.0.0.1:8080:8080 \
  -e CELL_AUTH_TOKEN="$CELL_AUTH_TOKEN" ghcr.io/yoonsunghyun-git/cell-mcp:v1.6.4
```

컨테이너는 `0.0.0.0`에서 수신하지만, `127.0.0.1`로만 포트를 열면 네트워크에는 노출되지 않습니다.

## 업그레이드

1. 지금 버전과 새 버전 사이의 [CHANGELOG](../CHANGELOG.md), 특히 **Upgrade notes**와 **Changed defaults**를 읽습니다.
2. 되돌릴 수 있게 현재 실행 파일을 남겨 둡니다(예: `cell-mcp-v1.6.3.exe`). Windows에서는 실행 중인 `.exe`를 덮어쓸 수는 없지만 이름은 바꿀 수 있습니다.
3. 새 버전을 설치합니다.
   - 릴리스 압축 파일: 실행 파일을 바꾸고 `checksums.txt`로 확인
   - `go install github.com/YoonSungHyun-Git/cell-mcp/cmd/cell-mcp@v1.6.4`
   - Docker: `docker pull ghcr.io/yoonsunghyun-git/cell-mcp:v1.6.4` 후 컨테이너를 다시 만듦
4. 서비스를 재시작합니다(`systemctl --user restart cell-mcp`, `launchctl kickstart -k ...`, 또는 예약 작업 중지 후 시작).
5. 새 버전이 떠 있는지 확인합니다.

   ```bash
   curl -s -H "Authorization: Bearer $CELL_AUTH_TOKEN" http://127.0.0.1:8080/status | grep '"version"'
   ```

   `/healthz`는 토큰 없이 게이트웨이가 올라오면 `200`을 돌려줍니다.

되돌리려면 이전 실행 파일(또는 이미지 태그)을 다시 두고 재시작합니다.
