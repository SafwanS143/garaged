# Home access: the app over home Wi-Fi

When the home internet or AWS is down, the app still opens and closes the garage from anywhere on the home Wi-Fi, straight to the Pi: no cloud, no DNS, no certificate authority. Session 14. The reasoning and the options weighed are in [v2.md, section 5](v2.md#5-local-network-fallback); this page is how it works and what to do when it matters.

## How it works

```mermaid
sequenceDiagram
  participant App as App (home Wi-Fi)
  participant LAN as garaged-lan
  participant G as garaged
  Note over App: cached while online: Pi address, port, certificate fingerprint
  App->>App: Face ID: LAN passkey signs (nonce, Pi fingerprint, this tap's DTLS fingerprint)
  App->>App: offer; builds the Pi's answer itself
  App->>LAN: STUN check to 192.168.12.x:4443
  LAN-->>App: ICE-lite reply, DTLS (Pi certificate must match the fingerprint)
  LAN-->>App: hello
  App->>LAN: the passkey assertion
  LAN->>LAN: allow-list: key, person active, list fresh
  App->>LAN: {"t":"cmd","id":"h-...","intent":"open"}
  LAN->>G: LAN socket: command (person, key)
  G->>G: checks the person again, then every door rule
  G-->>LAN: result
  LAN-->>App: ack
```

- **The channel.** WebRTC Direct, no-munging form (libp2p's v2): the app makes an ordinary offer, picks the Pi's ICE username and password itself, and builds the Pi's answer from what it cached while online (`lan` in the status call). The Pi is an ICE-lite, DTLS-server responder on one UDP port that learns each session from the STUN username. Mixed-content rules don't apply to WebRTC, and the Pi's certificate is pinned by fingerprint, so no CA or DNS is involved. Code: [device/lan/internal/direct](../device/lan/internal/direct), [web/src/lan/direct.ts](../web/src/lan/direct.ts).
- **Who you are.** A LAN passkey, separate from the sign-in passkey (that one belongs to the Cognito domain, which the app can't use): made under Settings → On this phone → "Use at home without internet", relying party the app's own host. The public key goes to `POST /me/lan-keys` (signed in, audited, admins get a push). Face ID signs a challenge that binds a random nonce to the Pi's certificate and to this tap's own DTLS certificate, whose key the browser never lets out: an assertion is useless on any other session, and a nonce is accepted once. Face ID runs first, then the channel (about 80 ms), then the assertion, so a slow Face ID never runs into the Pi's 5 s limit. The phone remembers its key's id and forgets it only when a fresh `GET /me` no longer lists it (removed by an admin, or turned off in another tab); Settings asks for one each time it opens. The same row lists the person's other phones and browsers with home access, each with Remove, so nobody has to ask an admin to tidy up (5 per person at most). Code: [device/lan/internal/gate](../device/lan/internal/gate), [web/src/lan/client.ts](../web/src/lan/client.ts).
- **The allow-list.** People (not removed), their status and their LAN public keys. The API Lambda publishes it, retained, on `garage/door-1/config` on every change (key added or removed; person restricted, allowed or removed), and the alerts Lambda republishes it daily at 09:00 UTC. The Pi may subscribe to that topic, never publish to it. Each list is stamped (`published_at`) before the Lambda reads the people table, with a consistent read, and garaged keeps the newest stamp it has seen: two changes close together can publish out of order, and the older list may still hold a phone that was just removed. garaged checks it and saves it for garaged-lan (`/var/lib/garaged/lan/acl.json`, group `garaged-lan`, read-only to it).
- **How old the list may be (D7: 7 days).** Counted on the Pi's monotonic clock from when it last heard the list, saved every 10 minutes, never from the wall clock (a power cut leaves the Pi's clock wrong). Past 7 days, nobody gets in over the LAN until the cloud is back. Time with the Pi switched off isn't counted. An age garaged can't read (a damaged file) counts as too old.
- **What a LAN session allows.** Status, open, close, stop, press: what family can do in the app, nothing more (no camera, no settings). A session lasts at most 10 minutes from one Face ID and ends when the app goes to the background. garaged-lan limits each person to 1 tap per 3 s and 20 an hour (stop exempt), like the cloud; garaged's own 3 s cooldown covers both paths. garaged checks the person and key against its own copy of the list again before the controller sees the command, which then applies every door rule as for a tap in the app (`app (Mom, at home)`): the motion check, never pressing while moving, the reversal pause.
- **Audit.** garaged writes each LAN command and its answer to `/var/lib/garaged/lan/audit.jsonl` (capped at 10,000) and publishes them on `garage/door-1/audit` once connected; each stays queued until IoT Core acknowledges it. Two IoT rules write the `cmd` and `ack` items to the audit table, keyed by the command id (`h-...`), so a resend rewrites the same items. Their role can only write ids starting `h-`. Times are corrected on upload if NTP stepped the clock since (same boot); from an earlier boot they're marked approximate. Activity shows them as "Mom, at home (offline)".

## Path selection in the app

Cloud first, always ([web/src/lan/path.ts](../web/src/lan/path.ts)). The app switches to home Wi-Fi only when the cloud can't do the job: the status call fails or takes over 3 s, or it says the Pi is offline (since session 14 the status call also checks IoT Core's disconnect event, within ~45 s, not just the 11-minute stale report). It shows "Internet down: using home Wi-Fi" and stays there until a status call succeeds with the Pi online. One path per tap: a tap is never retried on the other path. If the Pi's address has changed (DHCP during an outage), the app tries its mDNS name (`garage.local`) as a second candidate, with the same certificate so one Face ID covers both tries.

The app opens with no internet: the service worker serves the cached app (at once with no connection, after 3 s if requests just hang), and with home access on, Home starts from the last sign-in it saw, after waiting at most 4 s for `GET /me` (an outage can leave a request with no answer at all for a minute). When it goes to home Wi-Fi it starts the browser's WebRTC code at once, a one-off 1.2-1.3 s in desktop Chrome, so the first tap goes straight to Face ID. An access token that expired while Cognito was unreachable never signs anyone out: a 401 on an expired token is treated as an outage.

**Readiness probe.** On the cloud path, at most every 10 minutes, a phone with home access on opens a channel as far as the Pi's hello (no Face ID, nothing sent) and times it. A success rides on its next status call (`X-Lan-Probe: ok=1;ms=140`) and becomes the CloudWatch metrics `LanProbeOk` and `LanProbeMs`, and Device health's "Home access: Ready · checked 2 h ago, 140 ms". Failures aren't reported: away from home the probe fails anyway. No success in a week shows as a warning.

## The Pi's side

| Piece | Where | Locked down by |
| --- | --- | --- |
| `garaged-lan` | `/opt/garaged/bin/garaged-lan`, unit `garaged-lan.service` | its own user (group `garaged-lan` only: no `gpio`, `video`, `garaged` or `garaged-frames`), `IPAddressAllow` private ranges only (it can't reach the internet), `MemoryMax=64M`, no capabilities, `ProtectSystem=strict`, system-call filter |
| Its DTLS key | `/var/lib/garaged-lan/identity.pem`, `0400` | made on the Pi, never leaves it; `identity.json` next to it (`0644`) has the public fingerprint and port, which garaged puts in the shadow |
| The LAN socket | `/run/garaged/lan.sock`, group `garaged-lan`, `0660` | accepts `status` and `command` only; `/run/garaged` is `0751`, so garaged-lan can't open `garaged.sock` |
| UDP 4443 | nftables `inet garaged` | home subnet only (`lan4`), plus garaged-lan's own check that the phone is on one of the Pi's subnets |
| Settings | `/etc/garaged/garaged.toml` | `lan_socket = "/run/garaged/lan.sock"` turns it on (off by default); `lan_acl_max_age_s` |

`garagectl status` shows `lan` (the list's state, queued uploads, address and fingerprint). Logs: `journalctl -u garaged-lan` (every session, sign-in, refusal and command) and `journalctl -u garaged | grep lan:`.

## Runbook

**What the family sees during an outage.** A blue banner, "Internet down: using home Wi-Fi". The door shows its last known state; "Check the door" (Face ID) shows the real one. The big button works as usual; the first tap asks for Face ID, the next taps in 10 minutes don't. The camera says it needs the internet. Away from home Wi-Fi, nothing works until the internet is back: use the remote.

**It doesn't connect.**
1. Is the phone on the home Wi-Fi (not cellular only)? On iPhone, Wi-Fi without internet stays connected for local traffic even when cellular takes over the internet; that's fine.
2. `ssh garage-lan` (over the LAN, since Tailscale needs the internet) and `systemctl status garaged-lan garaged`.
3. `journalctl -u garaged-lan -n 50`: no "channel open" at all means the phone's packets aren't arriving (firewall: `sudo nft list ruleset | grep 4443`; or the Pi's address changed and `garage.local` didn't resolve). "refused: ..." says why.
4. "allow-list is ... old": the list is past 7 days. Nothing to do on the LAN; it refreshes the moment the Pi is online.

**Cut off a lost phone during an outage.** Remove can't reach the Pi until the internet is back. If it can't wait, unplug the Pi: the wall button and remotes keep working, and when it's back online the removal lands within seconds. If you can reach the Pi over the LAN, `sudo rm /var/lib/garaged/lan/acl.json` also stops everyone at once (it comes back from the cloud on the next connect, without the removed phone).

**Turn it off entirely.** Comment out `lan_socket` in `/etc/garaged/garaged.toml`, `sudo systemctl restart garaged && sudo systemctl disable --now garaged-lan`.

**After the outage.** Activity shows the offline taps within about a minute of the Pi reconnecting ("at home, offline"; "time approximate" if the Pi had restarted without a clock).

## Game day

Session 14's drill (the owner's checklist is in PLAN.md):

1. Restrict a test person while online. Pull the router's WAN cable (keep the router on).
2. Open and close from the iPhone home-screen app and from the Galaxy; one family member does it alone.
3. The restricted person is refused ("Your garage access is paused").
4. Power drill: pull the Pi's and the router's power together, restore with the WAN still out. The LAN path works with the Pi's clock wrong.
5. WAN back in: Activity shows the offline taps within about a minute.
6. From the laptop on the Wi-Fi: `nmap -sS -sU --top-ports 200 192.168.12.x`: only SSH, mDNS and UDP 4443 answer.

## Measured

| What | Result | When |
| --- | --- | --- |
| Spike, iPhone home-screen app, internet up | channel 85 ms (Pi: 68 ms), echo median 5 ms, Face ID + check 2.3 s, one tap 2.1 s | Dec 21 |
| Spike, iPhone Safari tab | channel 87 ms, one tap 2.9 s | Dec 21 |
| Spike, iPhone app, router WAN unplugged (Pi offline 75 s) | channel 146 ms (Pi: 81 ms), Face ID + check 2.3 s, one tap 2.1 s; iOS moved its internet to cellular and kept the LAN traffic on Wi-Fi | Dec 22 |
| Headless Chrome, real garaged-lan on the laptop | session (virtual passkey) 83 ms, channel 71 ms, probe 55 ms; no list, restricted and wrong certificate all refused with the right message | Dec 22 |
| Full app in headless Chrome: mocked cloud (answered, cut off, hanging), virtual passkey, real garaged-lan | 31/31: switch stays on across tabs and reopening, old keys removed from the phone, probe reported, internet cut -> home Wi-Fi -> check -> open, internet back, opens offline in 4.1 s with requests hanging, expired token offline keeps the sign-in, admin removal turns the phone's switch off | Dec 22 |
| Laptop on home Wi-Fi -> real Pi, probe (no passkey) | 99-120 ms after the browser's one-off WebRTC start-up (1.2-1.3 s, now done ahead); wrong certificate refused | Dec 22 |
| **Outage, owner's iPhone app, router WAN unplugged (Pi offline ~2 min)** | "Garage offline: using home Wi-Fi" (the phone kept internet on cellular). Check the door: channel 46 ms. Open, stop, press, press: **tap to relay 11, 39, 75 ms** (done-when: under 150 ms); the Pi pressed 0 ms after the command arrived (29 ms after a part-way motion check). A press 3 s after the stop was refused by the cooldown, as in the cloud. Four taps uploaded to the audit log the second the Pi reconnected, times exact. A first tap while the phone had dropped off the Wi-Fi said "Can't reach the garage on this Wi-Fi" and pressed nothing | Dec 22, 19:39 |
| `kill -9` mid-request | garaged-lan killed with a half-sent open on the LAN socket, and a client killed after a status request: nothing pressed, GPIO17 stayed `op dl`, garaged kept its PID, garaged-lan back in 3 s with the same certificate. A request without its newline is now ignored outright, and a client that leaves before the answer is one log line, not a traceback | Dec 22 |
