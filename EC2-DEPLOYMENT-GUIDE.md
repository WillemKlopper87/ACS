# ACS on AWS EC2 — Complete Deployment Guide

This guide walks through deploying the TR-069 ACS system on an Ubuntu EC2 instance, from instance launch through running all services with real devices.

## Quick start (recommended — single SSH session, no tmux needed)

### Brand new instance, nothing installed yet

Once you've done §1 (launched the instance and opened the security group
ports), SSH in and run one command — it installs every package in §2,
clones the repo (§3), and builds + starts the whole stack (§4-§6):

```bash
curl -fsSL https://raw.githubusercontent.com/WillemKlopper87/ACS/main/scripts/quickstart.sh | bash
```

The command fetches `main` from GitHub. On an existing installation it
fetches, checks out, and pulls the configured `GIT_REF` (default: `main`)
before rebuilding, so it deploys the latest merged commit. It refuses a
conflicting Git update rather than discarding local changes. Every package
step is idempotent, and it ends by calling `scripts/start.sh`, which always
stops whatever was running first. See the comment block at the top of
`scripts/quickstart.sh` for the environment variables that control it
(`REPO_URL`, `GIT_REF`, `GO_VERSION`, `ACS_PUBLIC_IP`, etc.). On EC2,
`start.sh` normally discovers the instance's **current** public IPv4 through
IMDSv2; set `ACS_PUBLIC_IP` only when metadata is unavailable or you want a
specific hostname/address in the printed URLs. Grafana and Prometheus are
localhost-only by default; set `ACS_MONITORING_PUBLIC=1` only for a controlled
lab and restrict those ports to your operator CIDR. If the repo is private,
set `REPO_URL` per §3 before running this.

If you'd rather run the steps yourself (or the one-liner above doesn't
fit your setup), §2 and §3 below cover the same ground manually.

### Already cloned, packages already installed

```bash
cd ~/ACS
./scripts/start.sh
```

This builds real binaries (not `go run`), backgrounds the CWMP gateway,
operator API, BSS/TMF adapter, USP controller, and frontend with `nohup` +
PID files, and prints the
console URL and login username at the end (passwords are redacted). Safe to rerun any time —
it stops whatever was running first. If you pull a fresh `git clone`,
run `chmod +x scripts/*.sh` once (Windows git doesn't always preserve
the executable bit across the repo).

```bash
./scripts/logs.sh    # tail the application logs together — watch for a device's first Inform here
./scripts/stop.sh     # stop everything cleanly
```

Credentials are generated once and persisted to `~/.acs-secrets.env` —
rerunning `start.sh` reuses them rather than regenerating (regenerating
on every run would give `cmd/acs` and `cmd/api` different secrets if
they're ever started from different shells, silently breaking auth).
**Do not delete the secrets file on an established installation**: rotating encryption, JWT and device authentication values without a controlled migration can strand enrolled CPEs or invalidate stored credentials. Back it up securely and use a deliberate rotation procedure.

The rest of this guide explains what the script does and how to
customize/harden it — read on if you want the manual steps or you're
troubleshooting something the script doesn't cover.

## 1. EC2 Instance Setup

### 1.1 Launch Instance

- **AMI**: Ubuntu 22.04 LTS or 24.04 LTS (free tier eligible)
- **Instance type**: `t3.medium` or larger (2vCPU, 4GB RAM minimum)
  - `t3.medium` is sufficient for development and small test fleets
  - `t3.large` (2vCPU, 8GB) for real fleets or production evaluation
- **Storage**: 20 GB root volume minimum, 50+ GB recommended if storing device logs/firmware
- **Network**: auto-assigned public IPv4 is sufficient for the first lab qualification; an Elastic IP/DNS name is recommended only for a persistent test fleet. A stop/start can change the auto-assigned address, so record the current IPv4 before each CPE session.

### 1.2 Security Group — Inbound Rules

Open only the ports needed for the selected test protocol. Use the CPE
management ranges or known test source addresses for device-plane ports and
the operator/VPN range for management ports. Do not use `0.0.0.0/0` for the
operator API, console, Grafana, or Prometheus.

| Port | Protocol | CIDR | Purpose |
|---|---|---|---|
| `7547` | TCP | `<cpe-management-cidrs>` | **CWMP gateway** — CPE Inform/RPC traffic. The production profile also enforces `ACS_CWMP_ALLOWED_CIDRS` in the application. |
| `3478` | UDP | `<cpe-management-cidrs>` | **STUN server** — optional NAT traversal and UDP Connection Request binding. |
| `5222` | TCP | `<cpe-public-egress-cidrs>` | **XMPP** (Prosody, opt-in `ACS_XMPP_ENABLED=1`) — CPEs behind CGNAT hold an outbound session for TR-069 Annex K XMPP Connection Request. See `docs/XMPP-CONNECTION-REQUEST.md`. |
| `9877` | TCP | `<usp-agent-cidrs>` | **USP WebSocket** — lab uses plaintext; production terminates TLS and authenticates a certificate-bound agent principal. |
| `1883` / `8883` | TCP | `<usp-agent-cidrs>` | **USP MQTT** — `1883` is lab plaintext; production uses TLS on `8883`. Open only the one you use. |
| `8080` | TCP | `<operator-cidr>` | **REST API** for the lab profile. Production binds it to loopback behind one authenticated HTTPS ingress. With the lab TLS front door on (docs/LAB-TLS.md) the API is on loopback too and `:8080` serves only the CPE file-transfer routes, so open it to the CPEs instead. |
| `5173` | TCP | `<operator-cidr>` | **Lab console**. Production binds it to loopback behind the same HTTPS origin as the API. |
| `3000` / `9090` | TCP | `<operator-cidr>` | Optional direct Grafana/Prometheus access for a controlled lab. Prefer SSH tunnels; production forbids direct publication. |
| `5432` | TCP | (none) | **PostgreSQL** — only for local connections; never expose to the internet. Leave closed. |
| `22` | TCP | `<your-ip>/32` | **SSH** — management access; use your IP, VPN, or a bastion security group. |

**Summary**:
```
Inbound: 7547/tcp from <cpe-cidrs>     (CWMP)
Inbound: 3478/udp from <cpe-cidrs>     (STUN, optional)
Inbound: 5222/tcp from <cpe-egress-cidrs> (XMPP Connection Request, optional)
Inbound: 9877/tcp or 8883/tcp from <usp-agent-cidrs> (USP, if used)
Inbound: 8080/tcp and 5173/tcp from <operator-cidr>  (lab only)
Inbound: 22/tcp from <your-cidr>   (SSH)
Outbound: allow all (default)
```

## 2. System Setup — Ubuntu Packages

SSH into the instance and run:

```bash
#!/bin/bash
set -e

# Update package lists
sudo apt-get update

# Install system dependencies
sudo apt-get install -y \
  build-essential \
  curl \
  wget \
  git \
  ca-certificates \
  gnupg \
  lsb-release

# Install the Go version currently pinned by scripts/quickstart.sh/backend/go.mod
curl -fsSL https://go.dev/dl/go1.26.11.linux-amd64.tar.gz -o /tmp/go.tar.gz
sudo rm -rf /usr/local/go
sudo tar -C /usr/local -xzf /tmp/go.tar.gz
echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.bashrc
source ~/.bashrc

# Install Node.js 22 LTS (for frontend build)
curl -fsSL https://deb.nodesource.com/setup_22.x | sudo -E bash -
sudo apt-get install -y nodejs

# Install Docker (for PostgreSQL container)
curl -fsSL https://download.docker.com/linux/ubuntu/gpg | sudo gpg --dearmor -o /usr/share/keyrings/docker-archive-keyring.gpg
echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/docker-archive-keyring.gpg] https://download.docker.com/linux/ubuntu $(lsb_release -cs) stable" | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
sudo apt-get update
sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin

# Add your user to docker group (so you don't need sudo)
sudo usermod -aG docker $USER
newgrp docker

# Install PostgreSQL client (for remote connections to the container)
sudo apt-get install -y postgresql-client

echo "System setup complete. Open a new shell or run: source ~/.bashrc"
```

Copy the script to the instance and run it, or paste the commands one by one.

## 3. Clone the Repository from GitHub

Clone `main` directly when the repository is public. If GitHub returns a
404/permission error because repository visibility has been restricted, use
one of the authenticated options below.

```bash
git clone --branch main https://github.com/WillemKlopper87/ACS.git ~/ACS
cd ~/ACS
git rev-parse HEAD
```

### Option A: SSH deploy key (recommended)

A deploy key is a repo-scoped SSH key with no expiry, so it's the best fit
for a long-lived EC2 instance — you don't need a personal token sitting on
the box.

1. Generate a key pair on the instance (no passphrase, so it can be used
   non-interactively):
   ```bash
   ssh-keygen -t ed25519 -f ~/.ssh/acs_deploy_key -N ""
   cat ~/.ssh/acs_deploy_key.pub
   ```
2. Copy the printed public key. On GitHub, go to the `ACS` repo →
   **Settings → Deploy keys → Add deploy key**, paste it in, leave
   "Allow write access" unchecked (read-only is enough to pull), and save.
3. Tell SSH to use that key for GitHub:
   ```bash
   cat >> ~/.ssh/config <<'EOF'
   Host github.com
     IdentityFile ~/.ssh/acs_deploy_key
     IdentitiesOnly yes
   EOF
   chmod 600 ~/.ssh/config
   ssh -T git@github.com   # should say "Hi WillemKlopper87/ACS! You've successfully authenticated"
   ```
4. Clone:
   ```bash
   cd ~
   git clone git@github.com:WillemKlopper87/ACS.git
   cd ACS
   ```

### Option B: HTTPS with a personal access token

Simpler to set up but the token needs to be rotated/renewed and grants
whatever scope you gave it, so prefer Option A for anything long-lived.

1. Create a fine-grained PAT at github.com → **Settings → Developer
   settings → Personal access tokens**, scoped to just the `ACS` repo with
   read-only Contents access.
2. Clone using the token in place of a password:
   ```bash
   cd ~
   git clone https://<token>@github.com/WillemKlopper87/ACS.git
   cd ACS
   ```
   (Or clone with the plain HTTPS URL and let `git` prompt — enter your
   GitHub username and the token as the password.)

Either way, verify the clone:
```bash
ls -la
# Should show: backend/, frontend/, infra/, deployment-testing-onboarding-guide.md, etc.
```

## 4. Start PostgreSQL (Docker)

From the repo root:

```bash
cd infra
export GRAFANA_ADMIN_PASSWORD=<real-password> ACS_GRAFANA_DB_PASSWORD=<real-password>
docker compose up -d postgres

# Wait a few seconds for it to initialize, then verify:
docker compose logs postgres
# Look for "database system is ready to accept connections"

# Test the connection:
psql -h localhost -U acs -d acs -c "SELECT 1"
# Password: acs (or whatever you configured in docker-compose.yml)
```

Note: `docker compose` interpolates the entire file before selecting services, so the Grafana service's mandatory password variables must be set even when starting only Postgres.

## 5. Backend Build & Setup

### 5.1 Build the Go binaries

**`scripts/start.sh` does this for you.** If building manually, always
pass an explicit `-o` — `go build ./cmd/acs` with no `-o`, run from
`backend/`, produces a binary literally named `acs` in the *current*
directory (`backend/acs`), not inside `cmd/acs/`. Running `./cmd/acs`
afterward hits the source directory instead of the binary and fails
with `Is a directory`.

```bash
cd ~/ACS/backend
mkdir -p bin
go build -o bin/acs ./cmd/acs
go build -o bin/api ./cmd/api
go build -o bin/bssadapter ./cmd/bssadapter  # optional, only for BSS integration testing
go build -o bin/probe ./cmd/probe            # optional: CLI diagnostics tool
```

Binaries land in `backend/bin/` — run them as `./bin/acs`, `./bin/api`, etc.

### 5.2 Set environment variables

Use `scripts/gen-env.sh` (in the repo root) rather than a hand-rolled
heredoc — it generates every credential **once** and persists them to
`~/.acs-secrets.env`, but does not print passwords by default. This matters more than it looks:
`cmd/acs` and `cmd/api` are separate processes, and if each one sources
a script that calls `openssl rand` fresh, they end up with *different*
Digest passwords / JWT secrets the moment they're started from different
shells or at different times — auth breaks silently and it's a genuinely
confusing thing to debug. `gen-env.sh` avoids that by generating once and
reusing on every subsequent source.

```bash
source ~/ACS/scripts/gen-env.sh
```

First run generates credentials, but normal startup does **not** print secret values. Use `scripts/show-cpe-setup.sh` for a redacted Nokia configuration view; use `scripts/show-cpe-setup.sh --show-secrets` deliberately in a private SSH session when entering the CPE credentials. Keep that output out of logs, screenshots and support tickets. For the operator login, read the existing `ACS_BOOTSTRAP_ADMIN_PASSWORD` securely from `~/.acs-secrets.env`; never paste it into issue comments.

**IMPORTANT**: `~/.acs-secrets.env` is created with `chmod 600` (owner-only),
but it's still plaintext on disk — treat it like any other credentials
file (back it up somewhere safe if you'll need it later, don't commit it
to git).

### 5.3 Run cmd/acs and cmd/api

**If you're using `scripts/start.sh` (recommended, see Quick Start at the
top of this guide), this is already done for you** — it builds and
backgrounds both processes with `nohup` so one SSH session is enough.

If you want to run them manually instead (e.g. for `screen`/`tmux`, or to
watch one in the foreground while debugging):

**Terminal 1 — CWMP gateway + STUN:**
```bash
cd ~/ACS/backend
source ~/ACS/scripts/gen-env.sh
go build -o bin/acs ./cmd/acs && ./bin/acs
```

Watch for logs like:
```
msg="CWMP gateway listening" addr=:7547
msg="stun server listening" addr=:3478
```

**Terminal 2 — REST API:**
```bash
cd ~/ACS/backend
source ~/ACS/scripts/gen-env.sh
go build -o bin/api ./cmd/api && ./bin/api
```

Watch for:
```
msg="REST API listening" addr=:8080
```

If both start cleanly (no error logs), you're ready for the next step.

Prefer a built binary (`go build` then run it) over `go run` for
anything you intend to leave running: `go run` wraps the real binary in
a subprocess, and a stray Ctrl+Z or dropped SSH session can leave that
subprocess running and holding its port (e.g. `:3478` STUN) even after
the wrapper you see in your terminal is gone — which then blocks the
next start attempt with "address already in use." A built binary has no
wrapper to lose track of.

## 6. Frontend Build & Deployment

### 6.1 Build the static site

**`scripts/start.sh` does this correctly already — read this section if
you're building manually, or if the console loads but shows "Failed to
reach the API".**

The frontend needs to know where `cmd/api` is *before* it's built —
`VITE_API_BASE_URL` gets compiled into the JS bundle at build time and
evaluated later in whoever's browser loads the page. Set it to
`localhost` and it silently means "the visitor's own machine," not this
server — every API call fails with no useful error beyond "Failed to
reach the API." Set it to your EC2 instance's actual public IP instead:

```bash
cd ~/ACS/frontend

# Replace with your instance's public IP (or domain, once you have one)
echo "VITE_API_BASE_URL=http://<ec2-public-ip>:8080" > .env.local

npm install
npm run build

# Output is in ./dist/ — a static HTML/JS/CSS bundle ready to serve
ls -la dist/
```

If you already built without this and are seeing "Failed to reach the
API" in the console: fix `.env.local` and rerun `npm run build` — the
old bundle in `dist/` has the wrong URL baked in and needs replacing,
restarting the static server alone won't fix it.

### 6.2 Serve the frontend (simple option)

**If you're using `scripts/start.sh`, this is already running.** It uses
`scripts/spa-server.py`, a small stdlib-only Python server:

```bash
python3 ~/ACS/scripts/spa-server.py 5173 ~/ACS/frontend/dist http://<ec2-public-ip>:8080
```

Python deliberately instead of `npm install -g http-server` — the global
npm install needs `sudo` on a stock Ubuntu instance (npm's default global
prefix is root-owned), which is one more permission hurdle for no real
benefit here. `python3` is already on every stock Ubuntu AMI and needs no
install.

**Why not plain `python3 -m http.server 5173`** (what this used to be):
the console routes by URL, so a reload or a deep link on any path other
than `/` — `http://<ip>:5173/dashboard` — asks the server for a file that
doesn't exist, and `http.server` answers:

```
Error response
Error code: 404
Message: File not found.
```

`spa-server.py` adds the `/index.html` fallback that makes those routes
work — the same `try_files $uri $uri/ /index.html` the Nginx option below
and the container image use — along with the same `/assets/` carve-out
(a stale content-hashed bundle must get a real 404, not HTML, so the app
can detect it and reload), the same security headers, and `no-store` on
`index.html` so a rebuild isn't shadowed by a cached page.

The third argument is the API origin; it goes into the page's CSP
`connect-src`, so it must match the `VITE_API_BASE_URL` the bundle was
built with (`start.sh` passes both from the same detected public IP).

Then open `http://<ec2-public-ip>:5173` in your browser and log in with
the existing admin username/password stored in `~/.acs-secrets.env`.

### 6.2 Alternative: Serve with Nginx (production)

For a more robust setup:

```bash
sudo apt-get install -y nginx

# Create Nginx config
sudo tee /etc/nginx/sites-available/acs > /dev/null <<EOF
server {
    listen 5173;
    server_name _;

    location / {
        root /home/ubuntu/ACS/frontend/dist;
        try_files \$uri \$uri/ /index.html;
    }

    location /api/ {
        proxy_pass http://localhost:8080;
        proxy_http_version 1.1;
        proxy_set_header Upgrade \$http_upgrade;
        proxy_set_header Connection 'upgrade';
        proxy_set_header Host \$host;
        proxy_cache_bypass \$http_upgrade;
    }
}
EOF

# Enable the site
sudo ln -sf /etc/nginx/sites-available/acs /etc/nginx/sites-enabled/
sudo nginx -t
sudo systemctl restart nginx
```

### 6.3 Grafana and Prometheus (started automatically)

`scripts/start.sh` brings up Prometheus, Alertmanager and Grafana from
`infra/docker-compose.yml` along with Postgres — the images are pulled on
first run, and Grafana's two datasources and its dashboards (fleet
health, CPE fleet, BSS integration, tenancy/site locator) are provisioned
from `infra/grafana/`, so there is no click-through setup.

`scripts/gen-env.sh` generates both passwords Grafana needs — the admin
login and the SELECT-only `grafana_ro` database role — stores them in
`~/.acs-secrets.env`, and writes them to `infra/.env` where compose picks
them up. `start.sh` then runs `scripts/grafana-db-role.sh` to create that
role before Grafana starts. The admin password is printed at the end of
`start.sh`.

Grafana publishes on `127.0.0.1:3000` only, so **no security group change
is needed** — tunnel to it:

```bash
ssh -L 3000:127.0.0.1:3000 -L 9090:127.0.0.1:9090 ubuntu@<ec2-public-ip>
# then open http://localhost:3000  (admin / the generated password)
```

To publish it on the instance's public IP instead:

```bash
ACS_GRAFANA_PUBLIC=1 ./scripts/start.sh
```

That puts a login page on the public internet — open `3000/tcp` to your
own address only, never `0.0.0.0/0`.

**Grafana for operators, through the console (recommended once TLS is in
place).** With the gate on, Grafana stays on loopback and operators open it
from the console's "Grafana" link: the console mints a 30-second,
single-use ticket, the proxy exchanges it for an HttpOnly cookie on
Grafana's own origin, and checks that cookie against the operator's
console session on every request. Grafana's own login still follows. A
console logout, password change or disabled operator ends Grafana access
at once.

- Only platform operators pass: a superadmin, or a role granted
  `monitoring.view` (manager and NOC by default) with **no customer
  scope**. Grafana's dashboards read every customer's data, so ISP-scoped
  operators are refused.
- Grafana keeps its own origin (another port such as `3443`, or
  `grafana.<domain>`), never a path under the console: a script inside
  Grafana could otherwise read the console's session token.

```bash
# in ~/.acs-secrets.env
export ACS_GRAFANA_GATE="1"
export ACS_GRAFANA_URL="https://<host>:3443"
```

Then install `infra/ingress/grafana-gate.nginx.conf` in nginx (certificate
paths and console address filled in), run `nginx -t`, reload, open
`3443/tcp` to your operators, and rerun `start.sh`.

Useful checks:

```bash
cd ~/ACS/infra
docker compose ps                      # grafana/prometheus/alertmanager state
docker compose logs --tail=50 grafana
curl -s http://127.0.0.1:3000/api/health
curl -s http://127.0.0.1:9090/api/v1/targets | head   # are the Go services 'up'?
```

## 7. Verify the Deployment

### 7.1 Check services are running

```bash
# CWMP gateway should respond to a ping-like request
curl -v http://localhost:7547/cwmp 2>&1 | head -20
# Expected: 405 Method Not Allowed or similar (CWMP expects SOAP, not GET)

# API should return health/metrics
curl http://localhost:8080/readyz
# /metrics is open in the lab profile only while ACS_METRICS_TOKEN is unset.
# With a token (required in production) send it:
curl -H "Authorization: Bearer $ACS_METRICS_TOKEN" http://localhost:8080/metrics | head
# Expected: Prometheus metrics

# Frontend should serve HTML
curl http://localhost:5173 | head
# Expected: HTML doctype and content
```

### 7.2 Log into the console

First record the instance's current public IPv4 from the EC2 console (or let `scripts/start.sh` print the IMDSv2-detected value). If the instance was stopped/started, do not reuse an old address.

Open `http://<current-ec2-public-ip>:5173` in a browser for the lab profile, with port 5173 restricted to your operator CIDR.

**Login**: admin / `<ACS_BOOTSTRAP_ADMIN_PASSWORD>`

You should see the Dashboard with 0 devices (fleet is empty initially).

## 8. Configure a CPE Device to Connect

On your CPE (e.g., ZTE ZOWEE 5G CPE Max 6), set:

| TR-069 Parameter | Value |
|---|---|
| `ManagementServer.URL` | `http://<current-ec2-public-ip>:7547/cwmp` for the controlled lab, or the reviewed HTTPS CWMP URL for production-like testing |
| `ManagementServer.Username` | value of `ACS_CWMP_BOOTSTRAP_USERNAME` |
| `ManagementServer.Password` | value of `ACS_CWMP_BOOTSTRAP_PASSWORD` |
| `ManagementServer.PeriodicInformEnable` | enabled |
| `ManagementServer.PeriodicInformInterval` | 60–300 seconds for qualification |
| `ManagementServer.ConnectionRequestUsername` | leave unchanged until the device's actual Connection Request behavior is discovered, or use the device-specific value you deliberately configure |
| `ManagementServer.ConnectionRequestPassword` | same rule as above |
| `ManagementServer.STUNEnable` | leave disabled for first contact unless STUN/Annex-G testing is in scope |
| `ManagementServer.STUNServerAddress` | current EC2 public/DNS address only when STUN is being qualified |
| `ManagementServer.STUNServerPort` | `3478` when enabled |

Save the settings. The CPE should send a **BOOTSTRAP** Inform within moments.
The dedicated bootstrap identity is constrained to first contact. After a
valid new-device Inform, ACS generates and installs a unique encrypted
per-device `CWMP_DIGEST` credential. That credential remains `PENDING` until
the CPE reconnects with it and reports the same bound identity, then becomes
`ACTIVE`. Do not replace this flow with the legacy fleet-wide
`ACS_DIGEST_USERNAME/PASSWORD` pair except during an explicitly controlled
lab compatibility investigation.

### 7.3 Verify device appears in console

Watch the `cmd/acs` logs for:
```
msg="Inform received" oui_serial="..." manufacturer="..."
msg="parameter discovery queued on BOOTSTRAP"
msg="parameter discovery completed" parameter_count=N
```

Then refresh the console Dashboard — the device should appear in the "DEVICES" count and "DEVICES BY ONLINE STATUS" section.

## 9. Systemd Services (Optional — for persistence)

`scripts/start.sh` (Quick Start, top of this guide) already gives you
processes that survive a dropped SSH session — systemd is a further
step up (auto-start on instance reboot, `systemctl` control, journal
logging) once you're past initial testing.

The examples below cover only `cmd/acs` and `cmd/api`; they are not a complete
replacement for `scripts/start.sh`, which also manages the BSS/TMF adapter,
USP controller, frontend, PostgreSQL, Prometheus, Alertmanager, and Grafana.

Two things below are easy to get wrong, so this section builds them
explicitly rather than by analogy to the manual steps in §5:

1. **Binary path**: `go build -o bin/acs ./cmd/acs` (with `-o`, as used
   throughout this guide) puts the binary at `backend/bin/acs`. Without
   `-o`, `go build ./cmd/acs` from the `backend/` directory puts it at
   `backend/acs` — *not* `backend/cmd/acs/acs`, which is a directory,
   not a binary, and will fail to start with a confusing error. Always
   build with an explicit `-o` for anything systemd will run.
2. **Env file format**: systemd's `EnvironmentFile=` only understands
   plain `KEY=value` lines — no `export`, no quotes, no `$(...)` command
   substitution. `scripts/gen-env.sh` already generates a
   systemd-compatible companion file for exactly this reason:
   `~/.acs-secrets.systemd.env`. Use that one here, not
   `~/.acs-secrets.env` (which is for `source`-ing in bash and uses
   `export`/quotes that systemd won't parse correctly).

First, build the binaries with explicit output paths:
```bash
cd ~/ACS/backend
go build -o bin/acs ./cmd/acs
go build -o bin/api ./cmd/api
source ~/ACS/scripts/gen-env.sh   # also regenerates ~/.acs-secrets.systemd.env
```

### cmd/acs service

```bash
sudo tee /etc/systemd/system/acs-cwmp.service > /dev/null <<'EOF'
[Unit]
Description=TR-069 CWMP Gateway & STUN Server
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=ubuntu
WorkingDirectory=/home/ubuntu/ACS/backend
EnvironmentFile=/home/ubuntu/.acs-secrets.systemd.env
ExecStart=/home/ubuntu/ACS/backend/bin/acs
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable acs-cwmp
sudo systemctl start acs-cwmp
sudo systemctl status acs-cwmp
```

### cmd/api service

```bash
sudo tee /etc/systemd/system/acs-api.service > /dev/null <<'EOF'
[Unit]
Description=TR-069 ACS REST API
After=network-online.target acs-cwmp.service
Wants=network-online.target

[Service]
Type=simple
User=ubuntu
WorkingDirectory=/home/ubuntu/ACS/backend
EnvironmentFile=/home/ubuntu/.acs-secrets.systemd.env
ExecStart=/home/ubuntu/ACS/backend/bin/api
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable acs-api
sudo systemctl start acs-api
sudo systemctl status acs-api
```

If you switch to systemd, stop anything `scripts/start.sh` left running
first (`scripts/stop.sh`) — otherwise both will fight over the same
ports.

View logs:
```bash
sudo journalctl -u acs-cwmp -f
sudo journalctl -u acs-api -f
```

## 10. Troubleshooting

### Device Inform never arrives

- **Check network**: from your laptop (not on the same LAN as the device), run `curl http://<ec2-public-ip>:7547` — if it times out, the security group isn't open or the instance isn't running.
- **Check device config**: verify the URL, username, password are exact. Device logs often show the ACS URL being used — screenshot it.
- **Check ACS logs**: watch `cmd/acs` logs for connection attempts. A 401 Unauthorized means credentials don't match.
- **Check the path**: the gateway now accepts CWMP POSTs on *any* path (a device provisioned with `http://host:7547/` or `/acs` still works), but run with `ACS_DEBUG=1` to see non-standard paths logged.
- **Elastic IP**: without one, the public IP changes on every stop/start and every provisioned CPE keeps calling the old address. Allocate an Elastic IP before rolling out devices.
- **NAT/CGNAT**: the Inform is CPE→ACS (outbound from the CPE), so it works through NAT — but if Informs don't arrive at all, check whether the ISP blocks outbound 7547 or a middlebox intercepts it; try `ACS_ADDR=:443`-style alternate ports as a diagnostic.

### Device connects but the session dies after the first Inform

CPE compatibility knobs on `cmd/acs` (all optional env vars):

| Variable | Default | When to change it |
|---|---|---|
| `ACS_AUTH_ALLOW_BASIC` | off | Set to `1` for CPE firmwares that only implement HTTP **Basic** auth (some Huawei/ZTE defaults). Combine with TLS — Basic is cleartext. |
| `ACS_TLS_MIN_VERSION` | `1.0` | The CWMP TLS listener accepts TLS 1.0+ with legacy (CBC / RSA-key-exchange) cipher suites, because many deployed CPEs cannot do TLS 1.2. Raise to `1.2` once your fleet is known-modern. |
| `ACS_RATE_LIMIT_IP_PER_SECOND` / `_BURST` | 20 / 40 | Raise if many CPEs sit behind one CGNAT IP — they share a per-IP budget and can rate-limit each other out (HTTP 429 in device logs). |

The gateway also (as of this revision) echoes the CPE's `cwmp:ID` header and CWMP namespace version (`cwmp-1-0`…`cwmp-1-4`) in InformResponse/TransferCompleteResponse, and accepts whitespace-only empty POSTs — all three were previously spec deviations that made strict CPE stacks (Huawei, ZTE, MikroTik, Zyxel among others) drop the session right after the Inform.

### TLS-specific failures

- Old CPEs rarely ship your CA roots: use a **full-chain** certificate (Let's Encrypt `fullchain.pem`, not `cert.pem`), and expect some devices to need certificate validation disabled or your CA pushed to the device.
- Test the handshake the way a legacy CPE would: `openssl s_client -connect <ip>:7547 -tls1` (and `-tls1_2`). A `handshake failure` at `-tls1` with default settings means `ACS_TLS_MIN_VERSION` was raised.
- Devices that fail TLS silently often fall back to retrying forever with no server-side log — packet capture (`sudo tcpdump -i any port 7547 -w cwmp.pcap`) shows the handshake reset.

### Device shows OFFLINE in console despite Informs arriving

- Check `cmd/acs` logs for session errors.
- Verify the database connection: `psql -h localhost -U acs -d acs -c "SELECT COUNT(*) FROM devices"`

### Console won't load

- Check `cmd/api` is running: `curl http://localhost:8080/readyz` (`/metrics` answers `401` without the bearer token once `ACS_METRICS_TOKEN` is set)
- Check frontend build: `ls ~/ACS/frontend/dist/index.html`
- Check Nginx (if using it): `sudo nginx -t` and `sudo systemctl status nginx`

### Grafana shows the login page but rejects the password

Grafana's session cookie is `secure`-flagged by default, and a browser
never stores such a cookie over plain HTTP — the login silently returns
to the login page. `scripts/gen-env.sh` writes
`GRAFANA_COOKIE_SECURE=false` to `infra/.env` for this HTTP-only
deployment; if you edited that file, or a proxy in front sets it back to
`true` over HTTP, that's the cause. The password itself is `admin` plus
the value `scripts/start.sh` printed (also in `~/.acs-secrets.env`).

### Grafana loads but the tenancy/BSS panels show a database error

Those panels query Postgres through the `grafana_ro` role. Create it and
restart Grafana:

```bash
cd ~/ACS
source scripts/gen-env.sh
scripts/grafana-db-role.sh
cd infra && docker compose restart grafana
```

`start.sh` does this for you, but skips it with a warning when `psql`
isn't installed (`sudo apt-get install -y postgresql-client`).

### "Error code: 404 — File not found" when reloading a page

Only `/` works, but `http://<ip>:5173/dashboard` 404s on refresh: the
frontend is being served by plain `python3 -m http.server`, which has no
SPA fallback. Rerun `./scripts/start.sh` — it serves the console with
`scripts/spa-server.py` (§6.2), which falls back to `index.html`. If the
old server is still running from a previous deploy, `./scripts/stop.sh`
kills it.

## 11. Updating from GitHub

**If you're using `scripts/start.sh`:**

```bash
cd ~/ACS
git pull origin main
./scripts/start.sh   # rebuilds binaries + frontend, restarts everything
```

For the one-command installer, rerunning `scripts/quickstart.sh` performs the
fetch/checkout/pull automatically. Confirm the deployed revision with
`git rev-parse HEAD` and compare it with the `main` commit shown on GitHub.

**If you set up systemd services (§9) instead:**

```bash
cd ~/ACS
git pull origin main

# Rebuild binaries
cd backend
go build -o bin/acs ./cmd/acs
go build -o bin/api ./cmd/api

# Restart services
sudo systemctl restart acs-cwmp acs-api

# For frontend changes
cd ../frontend
npm install && npm run build
sudo systemctl restart nginx  # or restart your HTTP server
```

## 12. Production Hardening Checklist

Before going to production:

- [ ] Allocate an Elastic IP or stable DNS name before provisioning CPEs.
- [ ] Set the protected bind address, CPE/USP CIDRs, server TLS certificate,
      key, and USP client CA; run `source scripts/gen-production-env.sh`, then
      start with `scripts/start-production.sh`.
- [ ] Run `scripts/security-preflight.sh` and `scripts/field-preflight.sh`.
- [ ] Provision each USP agent's certificate-fingerprint principal before it connects.
- [x] JWT signing (`ACS_JWT_SIGNING_SECRET`, min 32 bytes) — no longer a
      pre-production step: `cmd/api` refuses to start without it, so if the
      service is running at all this is already satisfied. The only way past
      it is the explicit `ACS_INSECURE_DEV_MODE=true` escape hatch, which must
      never be set on a public host.
- [ ] **If running `cmd/bssadapter`, set `ACS_INTERNAL_SERVICE_TOKEN`** — the same value on both `cmd/api` and `cmd/bssadapter`. Enabling `ACS_JWT_SIGNING_SECRET` (above) without this breaks BSS order dispatch and job-status lookups with `401`s the moment bssadapter calls back into the API — both processes log a `WARN` at startup if this is unset, easy to miss if you're not watching logs on first deploy.
- [ ] If running `cmd/bssadapter` for real BSS/CRM integrations, set `ACS_BSS_OAUTH_SIGNING_SECRET` and move integrations onto OAuth2 client-credentials (`bss-integration-guide.md` §3) rather than the legacy shared `ACS_BSS_API_TOKEN`
- [ ] Enable credential encryption (`ACS_CREDENTIAL_ENCRYPTION_KEY` is set) — this also covers device CLI/SSH credentials and VPN peer private keys, not just Connection Request credentials
- [ ] If using self-service password reset, configure `ACS_SMTP_HOST`/`_PORT`/`_USERNAME`/`_PASSWORD`/`_FROM` — unset, reset links are only ever written to the `cmd/api` log, not emailed
- [ ] Rotate the `ACS_BOOTSTRAP_ADMIN_PASSWORD` after initial login
- [ ] Restrict `:8080` security group to your operator IPs (not `0.0.0.0/0`)
- [ ] Set up CloudWatch logs or syslog forwarding for audit trail
- [ ] Configure RDS PostgreSQL instead of local Docker (for HA)
- [ ] Set up auto-scaling or a second instance as warm standby
- [ ] Document your deployment, credentials handling, and backup strategy

See `deployment-testing-onboarding-guide.md` §7 for the full environment
variable reference for the host services — this checklist only calls out the
ones easy to miss.

---

**Questions?** Refer to `deployment-testing-onboarding-guide.md` in the repo for device-specific configuration details, or `bss-integration-guide.md` if integrating with a BSS/CRM system.
