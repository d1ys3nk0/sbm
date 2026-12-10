# Sing-Box Manager

SBM manages a system-wide sing-box VPN on macOS. It validates named profiles, starts a single foreground or supervised background session, and selects a node using actual download checks. A background request survives reboot; an explicit stop clears that request.

## Install

Download the archive for your Mac from [SBM releases](https://github.com/d1ys3nk0/sbm/releases/latest), verify its SHA-256 digest against `checksums.txt`, and run `sudo ./sbm install`. The installer requires a separate sing-box installation. It installs `/opt/sbm/bin/sbm`, links `/usr/local/bin/sbm`, and registers the `io.github.d1ys3nk0.sbm` LaunchDaemon. `sudo ./sbm install --dry-run` previews installation. A new installation remains disconnected. `sudo sbm uninstall` stops the session and removes installation resources while preserving private data.

Private state lives under `/var/lib/sbm`, including named profiles, network policy, generated configuration, logs, and recovery records. The directory and its `profiles` subdirectory must be root-owned with mode `0700`; sensitive files use mode `0600`. The default sing-box path is `/opt/homebrew/bin/sing-box` on Apple Silicon and `/usr/local/bin/sing-box` on Intel. A root-owned `sing-box-bin.json` in the state directory may contain another absolute executable path as a JSON string.

## Profiles and sessions

```sh
sudo sbm subscribe main -
sudo sbm import office -
sudo sbm profiles
sudo sbm check main
sudo sbm start main
sudo sbm status --json
sudo sbm stop
sudo sbm run office
```

`subscribe NAME -` reads an HTTPS subscription URL from standard input. Subscription profiles use the host policy in `/var/lib/sbm/policy.json`; startup refreshes nodes and falls back to the last validated copy if refresh fails. `import NAME -` reads a local sing-box JSON configuration from standard input. It accepts a single selector containing every network node exactly once, with direct, block, and DNS outbounds preserved in the profile policy. Unsupported or ambiguous settings fail before the saved profile is changed. A local binary `geoip-ru` rule set with an absolute source path is converted to use `/var/lib/sbm/ru.srs`; transfer and validate that file separately before importing. The selector itself may contain only its type, tag, and outbounds. SBM validates the generated configuration with sing-box before saving the imported profile.

A sing-box policy can opt into session-managed system DNS with the top-level boolean `macos_dns: true`. Supply a sing-box `dns` configuration with the desired resolver rules. SBM adds a loopback listener on `127.0.0.1:1053` and registers it as the primary macOS resolver for the lifetime of the SBM session. macOS retains its more specific resolvers, including VPN split DNS and multicast DNS. The primary network service must use automatic DNS settings. If registration fails or the primary network service changes, SBM exits the affected session and lets its normal recovery run. The temporary override clears when its owning process exits.

`start NAME` records background intent and accepts startup asynchronously. `run NAME` runs a foreground session without saving boot intent. `stop` stops either mode and clears background intent; `toggle NAME` starts a stopped profile or stops the matching session. Stop the current session before changing its name or mode. Status distinguishes a running process from a successful download-based node check. Profile files, subscription URLs, generated configurations and logs may contain private information.

If `stop` reports that a previous session process may still exist, inspect the private `session-recovery.json` and identify the process independently. The stored PID is used only for a read-only liveness check; it is never used to signal a process. Once the process is confirmed absent, repeat `sudo sbm stop` to restore Tailscale and clear the recovery record. PID reuse can conservatively block recovery. If the record is missing or unreadable, inspect the active configuration and Tailscale recovery state before repairing the private files; preserve backups and do not infer process ownership from a PID alone.

For hosts requiring physical-uplink binding, the private `/var/lib/sbm/physical-uplink.json` may contain `true`. SBM selects an active Ethernet or Wi-Fi interface with IPv4, binds network and direct outbounds to it, and regenerates the session when the interface or its addresses change. An existing conflicting outbound binding is rejected.

`sudo sbm update-geoip` updates the applicable GeoIP rule set. SBM checks at startup, repeats successful checks after seven days, and retries failures hourly. During a session, a changed rule set is activated by restarting the owned sing-box process and verifying node connectivity and configured routes; failed activation restores the previous rules and retains a recovery journal if restoration cannot be confirmed. Configure optional private route checks in `/var/lib/sbm/route-checks.json` as a JSON array of objects containing `name`, `url`, and optional `expected_status` (default 200). These checks can cover proxy, direct, and tailnet destinations.

### Choose a subscription server

```sh
sudo sbm servers
sudo sbm select <server-id>
sudo sbm select --auto
```

Use `servers` during a foreground or background subscription session to list server names and IDs. Copy the full ID to `select`. Auto is the default and keeps the current server while it passes health checks. When you select a server, SBM tests it before switching and remembers the pin for that profile across reconnects. Switching may interrupt existing proxied connections. Use `status` or `status --json` to see the mode, pin, active server, and any selection issue.

If the requested server fails its download check, SBM keeps the previous selection. If a pinned server later goes offline, SBM retries it and blocks proxied traffic until it recovers or you change the selection. If a subscription refresh removes the server, the pin stays in place and status reports that the server is missing. Choose another listed server or use `select --auto` to resume automatic failover. Direct routes continue to follow the existing routing policy.

### Probe a destination route

```sh
sudo sbm probe 51.250.106.204
sudo sbm probe chatgpt.com
sudo sbm probe 194.87.104.177 --port 32123
```

`probe` opens one TCP connection through the Mac's normal network path and reports the route observed by the active SBM session. It prints the destination address and port, profile, outbound chain and matched rule. The default port is 443. For a hostname, SBM tests the first address returned by the system resolver and sends the TLS server name on port 443. Other ports use a TCP connection without application data.

A route verdict describes outbound selection independently of destination reachability. If sing-box does not record the connection, for example when it bypasses the tunnel, is rejected before tracking or closes too quickly to observe, the command reports that the route could not be determined.

### Override a destination route

```sh
sudo sbm proxy add 51.250.106.204
sudo sbm probe 51.250.106.204
sudo sbm proxy del 51.250.106.204
sudo sbm proxy list

sudo sbm direct add 192.168.0.0/16
sudo sbm direct add example.com
sudo sbm direct del example.com
sudo sbm direct list
```

Both lists accept IP addresses, CIDR subnets and ASCII domain names, including Punycode. The lists are shared by all profiles and take precedence over profile routing rules. A domain entry covers the domain and its subdomains. The most specific domain wins when the hostname is available. Otherwise, the longest matching IP prefix wins. For example, an explicit proxy IP can take precedence over a direct subnet. Equivalent entries cannot appear on both lists. Adding an existing entry or deleting an absent entry leaves the current session running.

An edit to a running session completes after the new rules are active. Restarting the managed sing-box process can briefly interrupt connections. Removing an entry restores the result of the remaining overrides and the profile policy. While SBM is stopped, edits are saved for the next start. The system service must support the new commands even when using a user-local build of the CLI.

## macOS notifications

SBM posts macOS notifications when a session connects, loses its verified connection, recovers, disconnects, or switches nodes. A switch shows the previous and current node, and a recovery shows both when the node changed.

Both foreground and background sessions deliver alerts to the active desktop user. Events that happen with no desktop user are skipped. Open **SBM** from Applications to request notification permission. The first alert can also ask macOS to allow notifications for **SBM**. To grant permission or send a test alert without changing the VPN session, run this as your desktop user:

```sh
open -n -a /Applications/SBM.app --args --test
```

In System Settings → Notifications, select **SBM** to enable banners and Notification Center history. Focus and the sender’s settings control banner presentation and previews.

## Development and releases

On macOS, `sh scripts/build-app.sh` builds the universal desktop app at `app/build/SBM.app`. To build an installable CLI from source, run the same command before building the Go executable so it embeds the signed app. Normal Go tests can run without building the notifier.

`task go:install` builds the notifier and installs the development CLI to `~/.go/bin/sbm`. Run it as your user. Use `sudo "$HOME/.go/bin/sbm" probe chatgpt.com` to invoke that binary with access to the running session.

Install Go 1.27.4 and run `go test -race ./...` and `go vet ./...`. A canonical version tag triggers the release workflow, which publishes Apple Silicon and Intel macOS archives and `checksums.txt` after checks pass.
