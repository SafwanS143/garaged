# Security

This opens a real garage door into the house, so it's treated like a front-door lock. This page is the threat model (what each credential can do if it's stolen, and how to cut it off), what the scans found, and what was accepted on purpose and why. Session 11; review it when anything here changes.

## What protects the door

- **Nothing from the internet connects in to the Pi.** It holds one outbound MQTT connection to AWS IoT Core (TLS, its own X.509 certificate) and, while someone watches, outbound WebRTC. The firewall drops every inbound connection except Tailscale, SSH from the home network and, since session 14, home access on UDP 4443 from the home network ([scripts/pi/firewall.nft](../scripts/pi/firewall.nft); [lan.md](lan.md)).
- **Every command goes through one Lambda** that checks who's asking (a Cognito login or a voice key), what they may do (family: open/close/status; close-only keys; admins only for settings, keys and people), whether they're restricted or removed (checked in DynamoDB on every request, so it applies on the next tap), the rate limit (1 per 3 s, 20 an hour), and writes the audit log *before* publishing.
- **The Pi applies the door's own rules** whatever the cloud sends: commands older than 10 s are dropped, never two presses for one command, never a press while the door moves except `stop`, `open` when open does nothing, and since session 11, no close by voice (Siri keys, Google Home) after the door reversed by itself, until someone has closed it from the app (which shows the live camera) or at the garage.
- **The relay can't stay on**: 400 ms pulse in try/finally, pin low from early boot, systemd pulls it low if garaged dies, hardware watchdog.
- **The wall button and remotes never depend on any of this.**

## Threat model: stolen credentials

| Credential | Where it lives | If stolen, the thief can | Cut it off |
| --- | --- | --- | --- |
| **Voice key** (Siri / Galaxy shortcut) | the phone's Shortcuts app | open/close/status (or close only, per key) from anywhere, within the rate limit, until revoked. Also take a photo of the garage, close-only keys included (owner's decision, Dec 27: the snapshot shortcut uses it). Never live video, cat photos, Activity, settings, keys or people. Every use that does something is audited with the key's name. | App → Settings → Voice and shortcuts → Restrict (instant, reversible) or Revoke. |
| **Family Cognito account** (passkey) | the phone's passkey store | open/close/status, snapshots, live video, Activity. No admin pages (403 in the Lambda). | Settings → People → Restrict (next tap fails) or Remove (disabled and signed out everywhere). A stolen access token alone dies within an hour, and the DynamoDB status check stops it on the next request anyway. |
| **Admin Cognito account** (the owner) | the owner's phone | everything above, plus mint voice keys, invite people, change alert settings. | Disable the user in the Cognito console (or `python scripts/people.py`), then review People and Voice keys for anything it added. The audit log shows what it did. |
| **Google Home link** | Google's servers (OAuth refresh token from our Cognito) | open/close/status as the linked person, PIN-checked if that person set one. | Unlink in the Google Home app, or Remove the person; revoke the Cognito app client's refresh tokens. |
| **The Pi's device certificate + key** | `/etc/garaged/certs` (key `garaged:garaged 0400`) | connect as `garage-door-1` only; receive this door's commands; publish fake door state, acks and timings; get short-lived credentials for this door's video channel only. It can't call the API, read the audit log, touch other AWS resources, or move the door by itself (that takes physical GPIO). Faked state could hide an open door from the app and the alerts. | Mark the certificate INACTIVE in IoT Core (`aws iot update-certificate --new-status INACTIVE`), then re-provision with `scripts/iot-provision.sh`. |
| **Root on the Pi** (stolen laptop SSH key: `safwan` has passwordless sudo) | — | everything the certificate can, plus press the relay directly. Same as being in the garage. | Remove the key from `~/.ssh/authorized_keys` (over Tailscale or the LAN), remove the laptop from the tailnet, and rotate the device certificate. |
| **Laptop AWS SSO session** | `~/.aws/sso/cache` on the laptop | AdministratorAccess to the AWS account for up to the session length: everything, including running up a bill. | IAM Identity Center → disable the user / revoke sessions. CloudTrail shows what it did; the budget alerts at US$1 and US$5. |
| **The laptop itself** | — | the SSO session (above), the Pi SSH key, Tailscale, the Terraform state bucket access. | Revoke all of the above: Tailscale admin console, `authorized_keys`, Identity Center. |
| **VAPID private key** (push) | SSM SecureString | send push notifications that look like ours to subscribed phones. No door access. | `go run ./cmd/vapid -rotate`; every phone re-enables alerts. |
| **LAN passkey** (home access, session 14) | the phone's passkey store (Face ID / fingerprint to use) | open/close/status over the home Wi-Fi only, as that person, 1 per 3 s and 20 an hour, for 10 minutes per Face ID. Useless away from the Wi-Fi, and an assertion is bound to one DTLS session. | Settings → People → that person's "Home access: ..." → Remove, or Restrict / Remove the person: reaches the Pi within seconds while it's online. During an outage: unplug the Pi (see [lan.md](lan.md), runbook). |
| **garaged-lan's DTLS key** | `/var/lib/garaged-lan/identity.pem` (`0400`, its own user) | pretend to be the Pi to a phone on the same Wi-Fi, and so collect assertions that are only good for that fake session. No door access: that needs the LAN socket and a person on the list. | Delete the file and restart garaged-lan: a new key, and phones learn its fingerprint from the next status call. |

Not in scope: someone physically in the garage (they can press the wall button), and the garage's own Security+ 1.0 remotes.

## What v2 adds (session 13)

| New thing | Who can reach it | Locked down by |
| --- | --- | --- |
| The always-on camera's frame ring, `/dev/shm/garaged-frames` | processes in group `garaged-frames` | written only by garaged; `0640`; readers can't touch the door: the control socket is group `garaged`, which `garaged-frames` members (the collector) aren't in |
| `garaged-vision`, the frame collector and night watch | nothing: it listens on nothing | its own system user (group `garaged-frames` only: no `gpio`, `video` or `garaged`); systemd `PrivateNetwork` (no network at all), `DevicePolicy=closed`, `ProtectSystem=strict` (writes only `/var/lib/garaged-vision`), no capabilities, `MemoryDenyWriteExecute`, `MemoryMax=400M`, `CPUQuota=200%`, `Nice=10`. A crash or a compromise can't press the relay or reach the internet |
| Saved frames, `/var/lib/garaged-vision` | the login user (group `garaged-frames`) | `0750` folders, `0640` files; they show the family and their cars, so they stay on the Pi and the laptop (`scripts/frames-pull.sh`), never git or AWS, except the one photo per cat below; capped at 8 GB |
| Cat photos (session 16, [vision.md](vision.md)) | anyone signed in to the app, through a 60 s link | the only pictures that leave the house without someone asking for them: one per cat visit, only in hours someone in the family has picked for themselves, and off unless somebody turns it on. Everyone signed in can see the photo in Activity, whoever asked for it. Private bucket, deleted after 7 days, never logged. Whoever is in the picture is in the photo |
| The night watch's messages | `garaged-vision` | garaged checks each one (id, size, JPEG) before publishing, and the Lambda checks again. Taken over, `garaged-vision` could add made-up cats to Activity and send each person who asked for cat alerts at most one notification per cooldown; it can't choose where a photo is stored or reach the door |
| Model files and NCNN | whoever can change them | SHA-256 pinned in the repo: the installer refuses another NCNN wheel, and the program another model |
| `confirm_motion` on a command | people in the app | the Lambda passes it only for a signed-in person sending `press`; the Pi honours it only from an `app (<name>)` source. Voice keys and Google can't skip the camera check |
| The WAN log topic `garage/door-1/wan` | the Pi's certificate (publish only) | IoT rule writes only `door-1#wan` items (IAM `LeadingKeys` condition) |
| The moves topic `garage/door-1/moves` (session 15) | the Pi's certificate (publish only) | IoT rule writes only `door-1#move` items; no names in them. A stolen certificate could fake a slow door, never move it |
| Open-Meteo, asked once a day by the alerts Lambda | outbound HTTPS only | gets the city's coordinates; its answer is only ever parsed as numbers between -60 and 60, and can at worst cause or hide a maintenance alert |

The motion check informs, never decides: it can only stop a press (or, from the app, ask first), never cause one.

## What home access adds (session 14)

The app can open and close the garage over home Wi-Fi with no internet ([lan.md](lan.md)). The new attack surface, and what locks it down:

| New thing | Who can reach it | Locked down by |
| --- | --- | --- |
| UDP 4443, `garaged-lan` | devices on the home Wi-Fi only (no port forward, no public IPv6 route) | nftables rule for the home subnet; garaged-lan admits only private addresses on the Pi's own subnets; at most 3 unauthenticated and 8 total sessions, 10 new per minute per address; 5 s from open to a good passkey assertion, one try; 4 KB messages, 10 a second; Go (memory-safe), Pion under govulncheck and Dependabot |
| `garaged-lan` itself | the network above | its own user with no `gpio`, `video`, `garaged` or `garaged-frames`; systemd `IPAddressAllow` private ranges only (it can't reach the internet even if taken over), `MemoryMax=64M`, no capabilities, `ProtectSystem=strict`, system-call filter. It can only talk to the LAN socket, which accepts `status` and `command` |
| The LAN socket, `/run/garaged/lan.sock` | group `garaged-lan` | garaged checks every command's person and key against its own copy of the allow-list, and that the list is fresh, before the controller sees it; then every door rule applies (cooldown, never while moving, reversal pause, motion check). A taken-over garaged-lan can act as any active person on the list, but no more than the app could, and every command is audited |
| LAN passkey on each phone | whoever holds the phone and passes Face ID | same strength as the sign-in passkey; enrolment needs a signed-in session, is audited (`lan_key.add`) and pushed to the other admins; Remove per key or per person |
| The allow-list, `garage/door-1/config` | the API and alerts Lambdas publish (`iot:RetainPublish` on that topic only); the Pi subscribes | the Pi's IoT policy can't publish there; garaged validates it before saving; garaged-lan can read it, not write it |
| Bounded staleness | anyone removed during an outage | 7 days (D7) on the Pi's monotonic clock, not the wall clock; time with the Pi off isn't counted; unknown age counts as too old |
| Offline audit, `garage/door-1/audit` | the Pi's certificate (publish only) | two IoT rules with their own role, which can only write audit items whose id starts `h-` (IAM `LeadingKeys`), so it can't touch a cloud command's record; a resend rewrites the same items |
| `lan` in the status call | signed-in people (not voice keys) | the Pi's LAN address, port and certificate fingerprint: not secrets (the fingerprint is public by design; it's what the phone pins) |
| Enrolment inherits sign-in strength | anyone who can sign in to the app | the sign-in itself; the password route is accepted (below) |

Tests: [device/lan/internal/gate/gate_test.go](../device/lan/internal/gate/gate_test.go) `TestStrangers`, the LAN version of the stranger test: 17 kinds of bad or missing assertion (unknown key, someone else's key id, wrong nonce, signed for another session or another Pi, other origin or relying party, no user verification, tampered signature, registration instead of sign-in, restricted person, commands or status before auth, junk and oversized messages), each refused, and nothing reaches garaged.

## What session 11 added

**AWS account**
- CloudTrail: a multi-region trail with log file validation into its own private bucket (1 year). `aws cloudtrail validate-logs` proves nothing was altered.
- IAM Access Analyzer (external access, free): flags anything shared outside the account.
- AWS WAF on CloudFront (rate limit per IP, AWS IP reputation, known bad inputs, and the common rule set in count mode for the soak week), at US$0 on CloudFront's flat-rate Free plan ([infra/main/waf.tf](../infra/main/waf.tf)).
- Security headers (CSP, HSTS, nosniff, frame and referrer policy) set by a CloudFront Function (the Free plan doesn't allow custom response header policies); API answers carry their own `nosniff` and a `default-src 'none'` CSP, errors included, and through API Gateway directly too.
- Account-level S3 Block Public Access (no bucket can ever be made public), and a strict IAM password policy (no IAM users sign in with passwords today; this covers any future one).
- Root MFA on (checked); budgets at US$1 and US$5 with email (checked).
- Prowler (Dec 17, ca-central-1 + us-east-1): 189 pass, 167 fail. Fixed: the account-level S3 block and the IAM password policy above. The rest are paid services, KMS keys, AWS Organizations features for multi-account setups, or checks that don't apply; each kind is in the table below. The raw report stays off the repo.

**Code review**: Claude Code's `/security-review` over the session's diff found no vulnerability at high confidence. It pointed out one safety gap, now fixed: right after a garaged restart, until the shadow was read back (a few seconds), a voice close couldn't yet know that close had been paused before the restart. The Pi now refuses voice close and press until that check is done (the app isn't affected).

**Code and CI** (fail the build): `govulncheck` (API and live helper), `npm audit --omit=dev`, `pip-audit`, Trivy on the Terraform, plus gitleaks from before, and Dependabot weekly. govulncheck found 4 Go standard-library issues and 1 in `golang.org/x/net`: fixed by Go 1.27.5 and x/net 0.64.0.

**The Pi**
- nftables inbound firewall (above), loaded before the network comes up.
- SSH per ssh-audit and the dev-sec baseline: only `safwan`, keys only, post-quantum key exchange first, no NIST curves, no SHA-1 or 64-bit MACs, no ECDSA host key, no forwarding, 3 tries, verbose logging. ssh-audit: 0 failures (was 7).
- Kernel and network sysctls (dev-sec, minus strict reverse-path filtering, which Tailscale needs), and unused network protocols (dccp, sctp, rds, tipc) disabled.
- Unattended upgrades now include the Raspberry Pi archive (kernel, firmware) and Tailscale, with an automatic reboot at 04:00 when an update needs one (the relay stays low through a reboot: 20/20 in session 5). The first big batch, which included the Wi-Fi stack, was installed attended on Dec 17 and the Pi rebooted: back on Wi-Fi in ~90 s, on AWS in 64 s, state kept.
- Lynis hardening index 66 → 72.

All of it is in [scripts/pi-setup.sh](../scripts/pi-setup.sh), so a rebuilt card gets the same.

## Outside check (Dec 18)

What a stranger can try, with no keys, tokens or certificates, and what happened. Every way in was refused.

- **Phone API:** API Gateway has no authorizer on any route; the Lambda checks every request itself (door number, then the Google route's own check, then a voice key or a Cognito access token, then the admin group for `/admin/*`). [stranger_test.go](../api/internal/api/stranger_test.go) sends 11 kinds of bad credentials to every route (22 on Dec 18; a new one has to be added to its list) through the real handler: none, junk, a made-up voice key, `alg: none`, HS256 with a guessed secret and with the public key as the secret, a valid-looking token signed with another RSA key, and properly signed tokens that are expired, ID tokens, for the Google client or from another pool. Every request gets 401, and nothing reaches the door, the audit log, the rate limits or the admin data. The live API wasn't probed this way, because the requests would carry real door commands. (This page used to call `GET /push/key` an open route. It isn't: it needs a signed-in person like the rest of `/push`.)
- **S3:** the snapshot, web, CloudTrail and Terraform state buckets answer 403 to anonymous list and get; a guessed file through CloudFront is 403.
- **IoT Core:** an MQTT connect without the device certificate is closed by AWS on all three paths (8883, 443 with ALPN, unsigned WebSocket), and the live-video credentials endpoint needs the certificate too.
- **AWS account:** root has MFA and no access keys, there are no IAM users, and Access Analyzer's only finding is the SSO admin role (trusted by Identity Center, expected).
- **The Pi:** no public address (IPv4 behind the router's NAT, no global IPv6). SSH is open only to the home network and the tailnet, key only, user `safwan` only; Tailscale SSH is off, and the tailnet has 3 devices, all the owner's. 0 failed SSH attempts in 7 days, and the firewall's drops were all home-network chatter. Two old SSH keys (a Fleetwright-era key from the Pi itself and an older laptop key) were removed, so only the `garaged-laptop` key logs in.
- **GitHub:** no secret in the repo's history (Trivy secret scan over every commit; the only key-shaped strings are the tests' dummy keys). CI has no AWS credentials or deploy role, so a compromised repo can't reach AWS or the Pi.

App sign-in also accepts a password (12+ characters) without MFA. Accepted by the owner on Dec 27 (see below). The API Gateway address (`execute-api…`) skips WAF; every check above still applies there, with API Gateway's 5 requests/s limit.

## Hardening pass (Dec 27)

**Input that could stop the daemon.** garaged ends itself on an unexpected error, on purpose: systemd restarts it with the relay off. So anything it reads that raises one is a way to keep the door from working from a phone (the wall button and remotes never depend on it). Several did:

| Input | Written by | What got through |
| --- | --- | --- |
| `/var/lib/garaged-lan/identity.json` | garaged-lan, the one process that listens on the network | a port like `1e999`, or deep nesting; also read with no size limit, through symlinks, and a named pipe there would have hung the loop |
| the night watch's outbox and `status.json` | garaged-vision | deep nesting, or a whole number too big for a float |
| commands, snapshot and live requests, the shadow | our AWS account only | the same, and an upload address with a bad port |
| the allow-list | our AWS account only | the same, and it's retained, so garaged would have stopped again on every connect |

None of them could move the door. The first two mattered most: those processes are sandboxed so that taking one over can't touch the door, and this was a way around that. All of it now goes through [untrusted.py](../device/garaged/untrusted.py), which has one way to fail. Upload addresses must also be plain ASCII with no user or port.

**garaged's own sandbox.** The one process with the relay had the loosest unit: 7.0 on `systemd-analyze security` (0 is best), against 2.5 for garaged-vision and 1.2 for garaged-lan. It's now 2.0: no capabilities, a system-call allow-list, no namespaces, no realtime, no other users' processes. `ExecStopPost`, which pulls the relay pin low, runs outside the sandbox as before (checked with `kill -9` on a test unit). CI fails if any of the three gets looser.

**Who may do what.** [access_test.go](../api/internal/api/access_test.go) lists who may use every route and tries each one as 11 kinds of caller, from an admin to a removed admin whose token is still good. A route that isn't in the table fails the test. Writing it showed that voice keys, close-only ones too, could take photos and read Activity, which this page said they couldn't. Activity is now only for people signed in to the app; photos stay (the table above).

**CI.** Actions are pinned to commits instead of tags, and don't leave the repo token on disk. [zizmor](https://github.com/zizmorcore/zizmor) checks the workflows. Dependabot waits 7 days before offering a new version (security fixes don't wait).

Randomized tests for all of this, and what they found: [testing.md](testing.md#random-tests).

## Accepted findings

Each was looked at and left on purpose. Revisit if the reason stops being true.

| Finding | Tool | Why accepted |
| --- | --- | --- |
| S3 buckets and CloudTrail use SSE-S3, not a customer-managed KMS key | Trivy AWS-0132, AWS-0015; Prowler | A KMS key is US$1/month, several times this project's whole bill, and adds key-policy separation, not stronger encryption. Every bucket is private, blocks public access and refuses plain HTTP. |
| Alarms SNS topic not encrypted | Trivy AWS-0095 | CloudWatch alarms can't publish to a topic using the AWS-managed SNS key; a customer key is US$1/month. Messages hold alarm names and numbers only. |
| GuardDuty, Security Hub, AWS Config off | Prowler | Paid (GuardDuty ~US$0.10-0.40/month here, the others more) for a one-person account; CloudTrail + Access Analyzer + budgets cover the basics. Owner's decision, Dec 17. |
| No custom domain: the app is on `*.cloudfront.net`, so the minimum viewer TLS version can't be pinned (AWS reports TLSv1), and passkeys are bound to the Cognito prefix domain | plan item | A domain costs ~US$11-15/year, and moving would make every family phone re-add its passkey and Google Home re-link. Phones negotiate TLS 1.3 anyway; the TLS 1.0/1.1 protocols are still offered on the shared domain, which matters only for very old clients. Owner's decision, Dec 17. |
| Calls straight to API Gateway (Google Home fulfillment, old shortcut URLs) aren't behind WAF | design | WAF can't attach to HTTP APIs. They still need a valid key or OAuth token, and get API Gateway's throttle (burst 10, 5/s) and the Lambda's per-door limits; Lambda concurrency is capped at 10 by the account. |
| `safwan` has passwordless sudo on the Pi | Lynis, plan | Owner's decision, Dec 17: quick deploys matter more, and root on the Pi can't do much more than `safwan` can to the door (it can already run `garagectl`). What it adds is the device key and the system; both are covered by the revoke steps above. SSH needs the laptop's key plus Tailscale or the home network. |
| SSH also allowed from the home network, not only Tailscale | plan | A way in if Tailscale is ever down; keys only, one user. The router has no port forwards. |
| curve25519 key exchange kept (not post-quantum) | ssh-audit (warning) | Offered after the post-quantum ones, for older clients (Windows' built-in OpenSSH). |
| Lynis: no separate /var and /home partitions, no auditd, AIDE, malware scanner, USB-storage blacklist, legal banner, password-aging rules | Lynis suggestions | Single-purpose box on an SD card; no interactive users; someone with physical access is already in the garage. |
| Lynis PKGS-7388 "no security repository" | Lynis warning | False positive: the repository is there (`/etc/apt/sources.list.d/debian.sources`, `trixie-security`) in Debian's newer deb822 format, which Lynis doesn't read. |
| Lynis KRNL-5830 "reboot needed" | Lynis warning | False positive after the Dec 17 reboot: the Pi 5 runs the `6.18.65+rpt-rpi-2712` kernel and Lynis compares it with the Pi 4 build of the same version (`vmlinuz-6.18.65+rpt-rpi-v8`) in /boot. No `/var/run/reboot-required`. The vulnerable-packages warning (PKGS-7392) cleared with the upgrade. |
| Web build tooling (`@preact/preset-vite` → `css-what`) has moderate advisories | npm audit (dev) | Build-time only; nothing from it ships in the app. CI audits only what ships (`--omit=dev`). |
| "Potential secret in Lambda code" (critical) | Prowler | False positive: the scanner matched generic `user:password@` patterns inside the compiled Go binaries (standard-library URL parsing strings). Secrets live in SSM (VAPID) and Cognito; gitleaks scans the repo in CI. |
| Root MFA is virtual, not hardware; root was used today | Prowler | Root has MFA; a hardware key is extra cost. Day-to-day work is IAM Identity Center; use it for the console too and keep root for the few root-only tasks. |
| AdministratorAccess on the SSO permission set | Prowler | One person runs the account and Terraform needs broad rights. CloudTrail records every call. |
| IAM group `terraform-users` with AdministratorAccess | Prowler | Made by hand on Dec 9, empty, not used by anything in this repo. **To do (owner): delete it** (`aws iam detach-group-policy` then `delete-group`, or the IAM console). |
| Confused-deputy conditions missing on `garaged-api`, `garaged-alerts` (trust Lambda) and `garaged-live-device` (trusts the IoT credentials provider) | Prowler | Each role trusts one AWS service acting on resources in this account only. Adding `aws:SourceAccount`/`SourceArn` conditions to these service principals risks the service failing to assume the role (the door API or live video down), for no practical gain here. |
| CloudWatch log groups: no KMS key, no data protection policy, 14-day retention | Prowler | KMS: US$1/month. Data protection policies bill per GB scanned; the logs hold no passwords or keys (tokens are hashed, URLs logged without signatures). 14 days is enough to debug; the audit log in DynamoDB keeps the history. |
| CIS metric-filter alarms (root use, console sign-in without MFA, IAM/S3 policy changes, unauthorized calls...) | Prowler | Needs CloudTrail into CloudWatch Logs plus ~14 alarms beyond the free 10: a few dollars a month. CloudTrail keeps the record and Access Analyzer flags exposure. |
| AWS Organizations items: SCP region deny, delegated admins, centralized root access, AI opt-out | Prowler | The organization exists only because IAM Identity Center needs one; there's one account. |
| Cognito password policy and MFA | Prowler, outside check | Everyone signs in with a passkey (phishing-resistant, device-bound). A password of 12+ characters still works without MFA; going passkey-only would need a different first sign-in for invites. Owner's decision, Dec 27: a phone's passcode is easier to guess than the password, so it isn't the way in worth closing. |
| DynamoDB: no KMS key, not in AWS Backup, some tables without PITR or deletion protection | Prowler | Data is encrypted at rest with AWS-owned keys. PITR and deletion protection are on for the tables that matter (tokens, people, audit, settings); the push, limits and events tables are rebuilt by use. |
| Lambda: no dead-letter queue; env vars not KMS-encrypted | Prowler | The API is synchronous; the alerts run's "retry" is the next run 5 minutes later. Env vars hold table names and endpoints, no secrets. |
| CloudFront: no access logs, no custom certificate; "security headers not enforced" | Prowler | Access logs and custom certs: see custom domain above; the Free plan doesn't include standard logs. Headers: false positive, they're set by a CloudFront Function, which Prowler doesn't look at. |
| WAF logging off | Prowler | Not included in the Free plan. Sampled requests and the WAF metrics are. |
| S3: no MFA delete, no access logging, snapshots unversioned | Prowler | MFA delete needs the root user's CLI. Snapshots are throwaway (7 days). The CloudTrail bucket is versioned and its logs are validated. |
| Inspector, Macie, Incident Manager, DRS, Bedrock items, "VPCs in different regions" | Prowler | Not used / paid / not applicable. |

## Cost

Measured, not estimated: Dec 1-17, 2026 usage was **US$0.08** (Cost Explorer, before credits; credits currently pay it). Kinesis Video was US$0.06 of that, most of it live-video testing in session 8b. A normal month is about **US$0.10-0.20**.

Session 11 added, per month: CloudWatch metrics, alarms, dashboard and email US$0 (within the always-free tier); IoT rules and lifecycle events under US$0.01; CloudTrail US$0 for the trail and cents a year for its log files; Access Analyzer US$0; WAF US$0 on the CloudFront Free plan (it would be ~US$9/month on pay-as-you-go, so if the distribution ever leaves the Free plan, remove [waf.tf](../infra/main/waf.tf) first). So the original estimate, well under US$0.50/month, still holds.

Budgets don't cap spending (AWS has no hard limit); they email at US$1 and US$5 of actual or forecast spend. The caps that do exist are the API Gateway throttle, the Lambda rate limits, and the account's Lambda concurrency of 10.
