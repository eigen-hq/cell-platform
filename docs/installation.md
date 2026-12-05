# Install a cell

This guide sets up a cell on your own server. Afterwards you can reach the console at `https://console.<your domain>` and install apps.

Duration: about 30 minutes, of which about 20 minutes are spent waiting for the setup.

## Overview

1. [Check the requirements](#requirements)
2. [Prepare the server](#1-prepare-the-server)
3. [Install the cell](#2-install-the-cell)
4. [Sign in](#3-sign-in)
5. [Set up backups](#4-set-up-backups)

Afterwards, as needed: [system mail](#set-up-system-mail), [mailboxes](#mailboxes), [more machines](#add-more-machines), [devices in the mesh](#connect-devices).

## Requirements

| | Required |
|---|---|
| Server | Freshly installed, with root access over SSH |
| Operating system | Ubuntu 24.04 LTS (recommended) |
| Processor | x86_64, 4 cores (at least 2) |
| Memory | 8 GB (at least 6) |
| Disk | 80 GB (at least 40) |
| Domain | A domain or subdomain for which you can set DNS records, for example `cell.example.com` |
| Email address | For the Let's Encrypt certificates |
| Backup target | An S3 bucket outside the server, for example Hetzner Object Storage. You set it up in the console after the installation. |

The installation and the join command check the memory, the free disk and the system before they start and say in plain words what is missing. A joining machine needs at least 2 GB of memory and 15 GB of free disk. A system other than Ubuntu 24.04 or 26.04 gets a warning.

> **Other systems:** Ubuntu 22.04 LTS and Debian 12 or 13 should also work, but are not tested yet. Older versions no longer receive security updates and are not supported.

## 1. Prepare the server

The examples show the Hetzner Cloud Console; with other providers the settings have similar names.

1. **Create a server** with Ubuntu 24.04.

   Do you plan to use more than one machine? Create a private network under *Networks* and attach the server to it **before** you install. The installation detects the network by itself.

2. **Create a firewall** (*Firewalls*, *Create Firewall*) and assign it to the server:

   | Direction | Protocol | Port | Source |
   |---|---|---|---|
   | Inbound | TCP | 80 | Anywhere |
   | Inbound | TCP | 443 | Anywhere |
   | Inbound | UDP | 3478 | Anywhere |
   | Inbound | TCP | 3478 | Anywhere |
   | Inbound | UDP | 49152-49407 | Anywhere |
   | Inbound | UDP | 41478 | Anywhere |
   | Inbound | TCP | 22 | Only your own IP address |

   Do not add outbound rules: then outbound traffic is allowed, which the cell needs.

   Do you want [mailboxes](#mailboxes) on your domain? Then also open inbound TCP 25, 465 and 993 from anywhere. You can add them later.

3. **Set a DNS record** at your domain provider:

   | Name | Type | Value |
   |---|---|---|
   | `*.cell.example.com` | A | Public IPv4 address of the server |

   One record is enough: all services of the cell live under this domain, for example `console.cell.example.com`.

   A whole domain works too: with `example.com` and the record `*.example.com`, the console is `console.example.com` and mail addresses end in `@example.com`. The cell never serves `example.com` itself, so it and `www.example.com` stay free for a website elsewhere; a record for a single name wins over the wildcard.

## 2. Install the cell

Log in to the server over SSH and run:

```bash
curl -fsSL https://get.eigen-platform.com | bash
```

The command downloads the latest release and asks for the domain and the email address. Before it sets anything up, it checks the DNS record and the ports and stops with an explanation if something is missing.

At the end, this appears:

```
  ✓ Cell ready in 18m 40s

  Console     https://console.cell.example.com
  User        admin
  Password    3f9c...
              Shown only now. The first sign-in replaces it.
  Backups     not set up yet: add a target in the console under Backups
  Backup key  9a1b...
              Shown only now. Keep it outside the cell: a restore into a new cell needs it.
```

Write down both values, for example in a password manager. They appear only this once.

> **Important:** Without the backup key, no backup can be restored into a new cell.

## 3. Sign in

1. Open `https://console.cell.example.com`.
2. Sign in as `admin` with the password from step 2.
3. Choose your own password, then set up the second factor with an authenticator app. The sign-in page asks for both the first time.

## 4. Set up backups

Without a backup target, the cell backs up nothing. Set it up before you put data into apps.

1. Create an S3 bucket, for example in Hetzner Object Storage, and generate access keys for it.
2. In the console, open *Backups* and enter provider, bucket and keys.
3. As a test, the cell creates a file in the bucket and deletes it again. If that works, the target applies to all apps from now on. If it does not, everything stays as it was, and the console shows the reason.

You can also set the target without the console, for example from a script or by an AI agent with an admin token: see [Backup target through the API](#backup-target-through-the-api).

## Set up system mail

The cell mails invites to new people and warns admins when an app needs attention. Without mail, nothing breaks: invites come back as links you hand over yourself, and warnings stay in the console.

You set mail up in the console under *Organization*, *System mail*, in one of two ways.

### The cell's own mail server

The cell has its own mail server. It needs no outside service, but receivers take its mail only when the server is set up like a proper mail server. This takes a few days the first time, because the hosting provider has to act.

1. **Open port 25 outbound.** Many providers, Hetzner among them, block outgoing mail on new servers. Ask their support to allow outgoing port 25 for your server.
2. **Set the reverse DNS (PTR).** At the hosting provider, set the server's reverse DNS to `mail.cell.example.com`. In the Hetzner Cloud Console it is under the server, *Networking*, the edit button next to the IP address.
3. **Add the DNS records.** The console shows each record under *System mail* with its exact value: SPF and DMARC as TXT records, the DKIM key as a TXT record at `mail._domainkey.cell.example.com`, the MX record for `cell.example.com` and an A record for `mail.cell.example.com` (the wildcard record from the installation usually covers it). Add them at your domain provider. Each record shows *Set* once DNS answers with it.
4. **Switch on.** Give at least one person a mail address, then press *Use the cell's own server*. The cell first checks that it reaches the mail servers of your people's addresses on port 25. If it does not, it changes nothing and tells you why.

A cell behind NAT, without a public address of its own, has no own mail server: use another server. The same holds when the server sends from another public address than the cell's (a second address, a different default route); the installer says so.

### Another mail server

Any mail service with SMTP works, for example your company's mail server or a mail delivery service. Press *Set up* (or *Use another server*) and enter server, port, sender address, login and password. The cell signs in once as a test and saves the settings only if that works. The connection must use TLS: STARTTLS on port 587, or TLS from the start on port 465.

## Mailboxes

With its own mail server, the cell keeps mailboxes for your people: `jane@cell.example.com` for the person with the username `jane`. People read and send their mail in any mail app (Apple Mail, Outlook, Thunderbird, a phone's mail app).

### What you do, what the cell does

The cell sets up the mail server, its certificate, the spam filter and the DKIM signature by itself. It cannot reach into your hosting provider's firewall or your domain provider, so these stay with you, on top of the DNS records and outbound port 25 from [the cell's own mail server](#the-cells-own-mail-server):

| You | Where | Why |
|---|---|---|
| Open inbound TCP 25, 465 and 993 | The provider's firewall and the server's own (ufw, nftables) | 25 receives mail from other servers, 465 sends from mail apps, 993 reads mail in mail apps |
| Set the MX record `cell.example.com MX 10 mail.cell.example.com` | Your domain provider | Other servers find your mail server through it |

The console shows each DNS record under *Organization*, *System mail* and whether DNS answers with it. It cannot see your firewall from inside the cell. Check the ports from another computer, not from the server:

```bash
nc -vz mail.cell.example.com 25
```

```bash
openssl s_client -connect mail.cell.example.com:993 -quiet
```

The first one says `succeeded` or `open`; the second one shows the server's greeting (`* OK`). Repeat the first one for port 465.

### Make a mailbox

1. In the console, open *Organization*, *Mailboxes* (it appears on a cell with its own mail server) and press *Add a mailbox*. Choose the person.
2. Open the mailbox and make a mail password for each device, for example *Phone*. The console shows it only this once.
3. In the mail app, add an account by hand (IMAP):

   | | |
   |---|---|
   | Email and login | `jane@cell.example.com` |
   | Password | the mail password from step 2 |
   | Incoming server (IMAP) | `mail.cell.example.com`, port 993, SSL/TLS |
   | Outgoing server (SMTP) | `mail.cell.example.com`, port 465, SSL/TLS |

Mail apps never get the person's cell password; each device has its own mail password, which you remove when the device is gone. Locking a person or removing them ends all their mail passwords at once; their mail stays until you remove the mailbox.

> **Note:** Mail is not in the backups yet. A cell with self-signed certificates (installed without an email for Let's Encrypt) works, but mail apps warn about its certificate.

## Add more machines

Prerequisite: the new machine meets the [requirements](#requirements) (x86_64 or arm64). In the same private network as the first one, it needs no open ports. Without a private network, the machines talk over their public addresses; then open TCP 6443, 5001 and UDP 51820 on every machine, **only for the addresses of the other machines**. Open them in the machine's own firewall and in the provider's network firewall, if it has one (cloud firewall, security group): the join itself works without them, but the machines then cannot share images. The machine's load needs no open port: its collector sends it to the cell.

1. In the console: *Machines*, *Add machine*.
2. Run the command shown on the new machine.

The machine appears in the console after a few minutes.

## Connect devices

Through the mesh, staff members reach the cell from their devices over an encrypted connection.

1. Install Tailscale: [tailscale.com/download](https://tailscale.com/download).
2. Run on the device:

   ```bash
   tailscale up --login-server=https://mesh.cell.example.com
   ```

3. Sign in in the browser with the cell account.

Administrators and members of the group `cell-mesh` are allowed. You manage groups at `https://auth.cell.example.com/if/admin/`.

## Updates

The same command as for the installation fetches the latest release:

```bash
curl -fsSL https://get.eigen-platform.com | bash
```

All settings and data are kept. You install a specific release with `CELL_VERSION`:

```bash
curl -fsSL https://get.eigen-platform.com | CELL_VERSION=v1.2.3 bash
```

## Watch the cell from outside

The cell checks itself every minute: its machines, Kubernetes and its own services (console: *Overview* and *Machines*). Point any uptime check at this address to hear when the cell cannot tell you itself:

```
https://api.cell.example.com/v0/health/public
```

It answers `ok` or `degraded` with HTTP 200, and `down` with HTTP 503 when the cell stopped checking itself; no answer is down as well. It says nothing more, so it can stay public.

## If something goes wrong

If an error occurs, the installation shows the failed step, the reason and the last lines of the log. The full log is in `/var/log/cell-install.log`.

| Message or behavior | Cause and solution |
|---|---|
| `*.cell.example.com has no DNS record` | The DNS record is missing or not active yet. Check the record, wait a few minutes, run again. |
| `ports 80/443 (tcp), 3478 (tcp, udp) or 41478 (udp) ... are taken` | Another program is using the ports, for example a web server or a TURN server. Stop it or use a dedicated server. |
| `Let's Encrypt could not check auth...` (step *Login page*) | Port 80 does not reach the server from the internet, so Let's Encrypt cannot verify the domain. Check the provider's firewall and the server's own (ufw, nftables rules that drop forwarded traffic), then run the installation again: it requests the certificate at once. |
| SSH connection dropped during the run | The run goes on. Follow it with `sudo tail -f /var/log/cell-install.log`. A second run started meanwhile stops with "another installation is running". |
| New machine does not appear | It is not in the private network of the first machine, or, over public addresses, the firewall blocks the ports between the machines. |
| System mail: "port 25 ... is not reachable from the cell" | The hosting provider blocks outgoing mail. Ask their support to open port 25, or use another mail server. |
| Mail from the cell lands in spam | A record under *System mail* shows *Missing*, or the PTR does not name `mail.cell.example.com`. |
| Mail sent to a mailbox does not arrive | The MX record shows *Missing* under *System mail*, or inbound port 25 is closed. Check it from another computer with `nc -vz mail.cell.example.com 25`. |
| Mail app cannot connect | Inbound port 465 or 993 is closed in the provider's firewall or the server's own. The login is the full address and a mail password from the console, not the cell password. |
| Mail app receives but cannot send | The app saved its outgoing server without a login, which cells before 2026-12-01 caused on port 25 (E-150). Set the outgoing server to `mail.cell.example.com`, port 465, SSL/TLS, password authentication, with the full address and the mail password. |
| Mail app warns about the certificate | The cell has self-signed certificates, or `mail.cell.example.com` has no A record to this server yet: the cell requests the certificate once DNS answers. |
| Backup target: test fails | The console gives the reason, usually a wrong key, a wrong bucket name or a read-only key. |
| Initial password not written down | On the server: `sudo k3s kubectl -n cell-system get secret identity-admin -o jsonpath='{.data.password}' \| base64 -d` (valid until the first sign-in replaces it) |
| Backup key not written down | On the server: `sudo k3s kubectl -n cell-system get secret backup-target -o jsonpath='{.data.password}' \| base64 -d` |

You can run the installation again at any time; it changes only what is missing.

## Reference

### Ports

| Port | From | Purpose |
|---|---|---|
| 80/TCP | Internet | Let's Encrypt verifies the domain; redirect to HTTPS |
| 443/TCP | Internet | Console, sign-in, API, all apps, mesh |
| 3478/UDP, 3478/TCP | Internet | The cell's TURN server: calls in apps that declare `needs.turn` get through NATs (E-252) |
| 49152-49407/UDP | Internet | The TURN server's relay ports |
| 41478/UDP | Internet | Mesh: direct connections between devices and cell |
| 25/TCP outbound | The cell to the internet | The cell's own mail server delivers mail; many providers open it only on request |
| 25/TCP | Internet | Only for mailboxes: other mail servers deliver mail to the cell |
| 465, 993/TCP | Internet | Only for mailboxes: mail apps send (465) and read (993) mail, both with TLS |
| Ports of apps | Internet | Only what an app declares (`access.ports`) and an admin approved; the app's page names each one. A firewall of your provider in front of the machine must let them through as well |
| 6443, 5001/TCP, 51820/UDP | Other machines of the cell only | Traffic between the machines (private network or public addresses). Never open to the internet. |

### Settings

For an installation without prompts, for example from a script, set settings as environment variables before `bash`:

```bash
curl -fsSL https://get.eigen-platform.com |
  CELL_DOMAIN=cell.example.com CELL_ACME_EMAIL=ops@example.com bash
```

The installation saves them in `/etc/cell/install.env`; later runs do not need them again.

| Variable | Meaning | Default |
|---|---|---|
| `CELL_VERSION` | Release that is installed | the latest |
| `CELL_DOMAIN` | Domain of the cell | asked for |
| `CELL_ACME_EMAIL` | Email for Let's Encrypt | asked for; empty: self-signed certificates |
| `CELL_INGRESS_IP` | Public address of the cell | address of the default route |
| `CELL_NODE_IP` | Address for traffic between the machines | address in the private network, otherwise `CELL_INGRESS_IP` |
| `CELL_PUBLIC_IP` | Where devices reach the cell, when a router in front of it forwards ports to `CELL_INGRESS_IP` (1:1 NAT); apps announce it for their ports (E-214) | `CELL_INGRESS_IP` |
| `CELL_BACKUP_S3_*` | Backup target already at installation (`ENDPOINT`, `REGION`, `BUCKET`, `ACCESS_KEY`, `SECRET_KEY`); on a later run another target goes through the same check and switch as one set in the console, and the run waits for it | none, set it up in the console |
| `CELL_BACKUP_S3_PRIVATE_NETWORK` | `true` allows an `http://` endpoint, only with a private IP address as its host (no host name); otherwise the endpoint must be `https://` | `false` |
| `CELL_BACKUP_PASSWORD` | Backup key; a later run with another one stops, the key encrypts the backups | generated |
| `CELL_LLM_API_KEY` | Anthropic key for the model gateway; set, it replaces the providers on every run with one named `anthropic` (E-280) | without it: an admin sets a provider in the console (Organization, Models); until then agent tasks wait |

### Backup target through the API

The console uses the same interface as scripts and AI agents. Give a script or an agent an account of its own: in the console under *Organization*, create a machine account, for example `backup-bot`, in the group `cell-admins`. The console shows its app password once. People get no app password: they sign in with their own password and second factor. The app password is exchanged for an access token, which is used to set the target:

```bash
curl -fsS https://auth.cell.example.com/realms/cell/protocol/openid-connect/token \
  -d grant_type=password -d client_id=cell-api -d 'scope=openid profile' \
  -d username=backup-bot -d password=<app password>
# access_token from the response:
curl -fsS -X PUT https://api.cell.example.com/v0/backup-target \
  -H 'Authorization: Bearer <access_token>' -H 'Content-Type: application/json' \
  -d '{"endpoint": "https://fsn1.your-objectstorage.com", "region": "fsn1",
       "bucket": "<bucket>", "accessKey": "<access key>", "secretKey": "<secret key>"}'
```

`GET /v0/backup-target` shows the target and the result of the test. The full description of the API is at `https://api.cell.example.com/openapi.yaml`.
