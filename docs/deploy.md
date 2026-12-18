# Running cell-mcp as a service

English | [한국어](deploy.ko.md)

A resident gateway runs once per machine and every MCP client connects to `http://127.0.0.1:8080/mcp`. This page shows how to start it at boot or login and how to upgrade it.

The examples assume:

- the binary at `/usr/local/bin/cell-mcp` (Linux/macOS) or `%USERPROFILE%\go\bin\cell-mcp.exe` (Windows, from `go install`)
- a config file at `~/.cell-mcp/cell.yaml` with `upstream.auth_token` set
- `-watch`, so changes to `servers:` in the config apply without a restart

cell-mcp stops cleanly on `SIGINT`/`SIGTERM` (Ctrl-C on Windows): downstream servers are shut down and spill files removed.

## Linux (systemd, per user)

`~/.config/systemd/user/cell-mcp.service`:

```ini
[Unit]
Description=cell-mcp gateway
After=network-online.target

[Service]
ExecStart=/usr/local/bin/cell-mcp -config %h/.cell-mcp/cell.yaml -watch
Restart=on-failure
RestartSec=5
# Keep secrets out of the unit file; put CELL_AUTH_TOKEN=... in this file (chmod 600).
EnvironmentFile=-%h/.cell-mcp/env

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload
systemctl --user enable --now cell-mcp
journalctl --user -u cell-mcp -f
# Keep it running after logout:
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
launchctl kickstart -k gui/$(id -u)/io.github.cell-mcp   # restart
```

## Windows (Task Scheduler, at logon)

cell-mcp is a console program, not a Windows service. Run it at logon with Task Scheduler (PowerShell):

```powershell
$exe = "$env:USERPROFILE\go\bin\cell-mcp.exe"
$action = New-ScheduledTaskAction -Execute $exe -Argument "-config `"$env:USERPROFILE\.cell-mcp\cell.yaml`" -watch"
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$settings = New-ScheduledTaskSettingsSet -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit 0
Register-ScheduledTask -TaskName "cell-mcp" -Action $action -Trigger $trigger -Settings $settings
Start-ScheduledTask -TaskName "cell-mcp"
```

Stop it with `Stop-ScheduledTask -TaskName cell-mcp`. To run it as a real service before anyone logs on, wrap it with a service manager such as NSSM or WinSW.

## Docker

```bash
docker run -d --name cell-mcp --restart unless-stopped -p 127.0.0.1:8080:8080 \
  -e CELL_AUTH_TOKEN="$CELL_AUTH_TOKEN" ghcr.io/yoonsunghyun-git/cell-mcp:v1.6.4
```

Publishing on `127.0.0.1` keeps the gateway off the network even though the container listens on `0.0.0.0`.

## Upgrading

1. Read the [CHANGELOG](../CHANGELOG.md) entries between your version and the new one, especially **Upgrade notes** and **Changed defaults**.
2. Keep the current binary so you can roll back, for example `cell-mcp-v1.6.3.exe`. On Windows a running `.exe` can be renamed but not overwritten.
3. Install the new version:
   - release archive: replace the binary and check it against `checksums.txt`
   - `go install github.com/YoonSungHyun-Git/cell-mcp/cmd/cell-mcp@v1.6.4`
   - Docker: `docker pull ghcr.io/yoonsunghyun-git/cell-mcp:v1.6.4` and recreate the container
4. Restart the service (`systemctl --user restart cell-mcp`, `launchctl kickstart -k ...`, or stop and start the scheduled task).
5. Check that the new version is serving:

   ```bash
   curl -s -H "Authorization: Bearer $CELL_AUTH_TOKEN" http://127.0.0.1:8080/status | grep '"version"'
   ```

   `/healthz` needs no token and returns `200` once the gateway is up.

To roll back, put the previous binary (or image tag) back and restart.
