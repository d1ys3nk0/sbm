# Sing-Box Manager

SBM manages a system-wide sing-box VPN on macOS. It validates named profiles, starts a single foreground or supervised background session, and selects a node using actual download checks. A background request survives reboot; an explicit stop clears that request.

## Install

Download the archive for your Mac from [SBM releases](https://github.com/d1ys3nk0/sbm/releases/latest), verify its SHA-256 digest against `checksums.txt`, and run `sudo ./sbm install`. The installer requires a separate sing-box installation. It installs `/opt/sbm/bin/sbm`, links `/usr/local/bin/sbm`, and registers the `io.github.d1ys3nk0.sbm` LaunchDaemon. `sudo ./sbm install --dry-run` previews installation. A new installation remains disconnected. `sudo sbm uninstall` stops the session and removes installation resources while preserving private data.

Configuration lives under `/etc/sbm`. Use `profiles/NAME.json` for outbound profiles and `policies/NAME.json` for independent sing-box policies. The directories are root-owned with mode `0700` and JSON files are regular root-owned files with mode `0600`. Use formatted JSON. Runtime state, validated subscription caches, per-profile pins and global route overrides live under `/var/lib/sbm`.

The default sing-box path is `/opt/homebrew/bin/sing-box` on Apple Silicon and `/usr/local/bin/sing-box` on Intel. To use another executable, set `/etc/sbm/sing-box-bin.json` to an absolute path as a JSON string. Optional Tailscale CLI, physical-uplink and route-check settings also live in `/etc/sbm`.

To upgrade a stopped installation, run `sudo ./sbm install --dry-run` before applying the install. SBM converts the legacy host policy to `except-ru`, splits imported configurations, and leaves original files in the state directory for recovery. To rename an existing legacy subscription during migration, include `--rename-subscription OLD NEW` in both commands. The installer copies the matching cache and pin without printing private values. If an upgrade fails during service replacement, it restores the prior selection and managed installation files. Restart the install command to retry.

## Profiles and sessions

```sh
sudo sbm subscribe main -
sudo sbm import office -
sudo sbm profiles
sudo sbm policies
sudo sbm check -o main -p except-ru
sudo sbm start -o main -p except-ru
sudo sbm status --json
sudo sbm stop
sudo sbm run office -p office
```

A subscription profile has the form `{"type":"subscription","url":"https://example.invalid/subscription"}`. A manual profile has `"type":"manual"` and an `outbounds` array of native sing-box network nodes. A policy contains routing, TUN and DNS settings and one selector placeholder such as `{"type":"selector","tag":"proxy"}`. It can also contain direct, block and DNS outbounds. Routes refer to the selector's tag. SBM fills the selector from the selected profile and validates the result with sing-box.

`subscribe NAME -` reads an HTTPS URL from standard input and saves the profile and its validated cache. You can also write a subscription profile directly. If its cache is missing or the URL changes, SBM fetches and validates nodes from the configured URL before accepting the pair. Startup refreshes the cache and falls back to the last validated copy for the same source. `check` can validate a fresh subscription without saving a cache. `import NAME -` splits a sing-box JSON configuration into a profile and policy with the same name. The input must contain one selector listing every network node exactly once. A local binary `geoip-ru` rule set with an absolute source path uses `/var/lib/sbm/ru.srs` in generated configurations. Transfer and validate that file separately before importing.

A sing-box policy can opt into session-managed system DNS with the top-level boolean `macos_dns: true`. Supply a sing-box `dns` configuration with the desired resolver rules. SBM adds a loopback listener on `127.0.0.1:1053` and registers it as the primary macOS resolver for the lifetime of the SBM session. macOS retains its more specific resolvers, including VPN split DNS and multicast DNS. The primary network service must use automatic DNS settings. The temporary override clears when its owning process exits.

During a brief disruption such as a DHCP renewal, SBM keeps sing-box running for up to five seconds while it checks for the original service and resolver. If the temporary registration disappears, SBM adds it again only on the original service with automatic DNS. During this interval macOS may send queries to another resolver. A different primary service, conflicting DNS settings, loss of the registration process or a timeout ends the session.

Background sessions retry after five seconds. Consecutive unsuccessful attempts double the delay up to five minutes. A successful health check resets the delay to five seconds. When a session ends, its health returns to `unknown`.

`start`, `run`, `toggle` and `check` accept `-o NAME` or `--outbound NAME` and `-p NAME` or `--policy NAME`. A positional name is an alias for the outbound profile. Supply both names for the first selection. On later commands each omitted name comes from the last accepted pair. `check` validates without saving the selection. `start` remembers the pair and accepts background startup asynchronously. `run` remembers the pair for a foreground session. Stop before changing an active pair or its mode. `stop` clears boot intent and preserves the remembered pair. Status shows the active, desired and last selections alongside connection health.

If `stop` reports that a previous session process may still exist, inspect the private `session-recovery.json` and identify the process independently. The stored PID is used only for a read-only liveness check; it is never used to signal a process. Once the process is confirmed absent, repeat `sudo sbm stop` to restore Tailscale and clear the recovery record. PID reuse can conservatively block recovery. If the record is missing or unreadable, inspect the active configuration and Tailscale recovery state before repairing the private files; preserve backups and do not infer process ownership from a PID alone.

For hosts requiring physical-uplink binding, the private `/etc/sbm/physical-uplink.json` may contain `true`. SBM selects an active Ethernet or Wi-Fi interface with IPv4, binds network and direct outbounds to it, and regenerates the session when the interface or its addresses change. An existing conflicting outbound binding is rejected.

`sudo sbm update-geoip` updates the applicable GeoIP rule set. SBM checks at startup, repeats successful checks after seven days, and retries failures hourly. During a session, a changed rule set is activated by restarting the owned sing-box process and verifying node connectivity and configured routes; failed activation restores the previous rules and retains a recovery journal if restoration cannot be confirmed. Configure optional private route checks in `/etc/sbm/route-checks.json` as a JSON array of objects containing `name`, `url`, and optional `expected_status` (default 200). These checks can cover proxy, direct, and tailnet destinations.

### Diagnose connection health

```sh
sudo sbm status
sudo sbm status -v
sudo sbm status --json
```

For manual and subscription profiles, `status` shows the selected server, the age and duration of the latest completed check, and a summary of download and route probes. When health is poor, look for the reason and the last healthy server. A route failure can leave a server active. If SBM has blocked proxy traffic, the status shows that separately from an unknown selection.

Use `-v` or `--verbose` to see full server IDs, each attempted server, provider timings, HTTP results, download sizes and named route checks. For example, a failed route can produce this summary even though the download succeeded.

```text
Health: unhealthy
Server selection: auto
Active server: Amsterdam 01
Last check: 8s ago (8342 ms)
Probes: download passed, routes 1/3 passed
Reason: Route check "proxy": timeout
Last healthy: 46s ago (Amsterdam 01)
```

One successful download is enough. SBM cancels the other provider if it is still running. Route checks stop at the first failure. Status reads the session's in-memory results without starting network requests. During a check, the previous completed result stays visible. A new session starts with no history.

`--json` includes the full diagnostics with or without `-v`. The optional `last_check` and `last_healthy` fields appear as results become available, and `check_in_progress` is true during a check. An older service can still report basic status. Update the service as well as the CLI to see detailed results.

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

`probe` opens one TCP connection through the Mac's normal network path and reports the route observed by the active SBM session. It prints the destination address and port, profile, policy, outbound chain and matched rule. The default port is 443. For a hostname, SBM tests the first address returned by the system resolver and sends the TLS server name on port 443. Other ports use a TCP connection without application data.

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

Both lists accept IP addresses, CIDR subnets and ASCII domain names, including Punycode. The lists are shared by all profiles and take precedence over policy routing rules. A domain entry covers the domain and its subdomains. The most specific domain wins when the hostname is available. Otherwise, the longest matching IP prefix wins. For example, an explicit proxy IP can take precedence over a direct subnet. Equivalent entries cannot appear on both lists. Adding an existing entry or deleting an absent entry leaves the current session running.

An edit to a running session completes after the new rules are active. Restarting the managed sing-box process can briefly interrupt connections. Removing an entry restores the result of the remaining overrides and the selected policy. While SBM is stopped, edits are saved for the next start. The system service must support the new commands even when using a user-local build of the CLI.

## macOS notifications

SBM posts macOS notifications when a session connects, loses its verified connection, recovers, disconnects, or switches nodes. A switch shows the previous and current node, and a recovery shows both when the node changed.

Both foreground and background sessions deliver alerts to the active desktop user. Events that happen with no desktop user are skipped. Open **SBM** from Applications to request notification permission. The first alert can also ask macOS to allow notifications for **SBM**. To grant permission or send a test alert without changing the VPN session, run this as your desktop user:

```sh
open -n -a /Applications/SBM.app --args --test
```

In System Settings → Notifications, select **SBM** to enable banners and Notification Center history. Focus and the sender’s settings control banner presentation and previews.

## Development and releases

On macOS, `sh scripts/build-app.sh` builds the universal desktop app at `app/build/SBM.app`. To build an installable CLI from source, run the same command before building the Go executable so it embeds the signed app. Normal Go tests can run without building the notifier.

Release packaging downloads the pinned signed notifier and verifies its checksum and source inputs. When `app/` or `scripts/build-app.sh` changes, run the **Build notifier** workflow on the pull request branch with a new `notifier-vN` tag, then update `notifier.lock` with the pin printed by the workflow before merging. Helper releases are excluded from the latest app release.

`task go:install` builds the notifier and installs the development CLI to `~/.go/bin/sbm`. Run it as your user. Use `sudo "$HOME/.go/bin/sbm" probe chatgpt.com` to invoke that binary with access to the running session.

Install Go 1.27.5 and run `go test -race ./...` and `go vet ./...`. A canonical version tag triggers the release workflow, which publishes Apple Silicon and Intel macOS archives and `checksums.txt` after checks pass.
