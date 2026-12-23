# Security

**tiny-cloud is a learning project. Do not run code you do not trust on it.**

It uses the same kernel features as Docker, but it is young, written for clarity, and nobody has audited it. All containers share the machine's kernel: one kernel bug, or one mistake here, is enough to escape. Platforms that run strangers' code put a virtual machine around every tenant.

## What is protected, and how

**Containers.** All seven namespaces, an unprivileged host user, `pivot_root`, a minimal `/dev`, no `/sys`, masked `/proc` paths, nine remaining capabilities, `no_new_privs`, a seccomp filter, and kernel limits on memory, CPU and processes. [RUNTIME.md](RUNTIME.md) explains each. A test program attempts to break out and must be refused every time.

**Images and archives.** Every manifest and layer is checked against its digest. Unpacking cannot leave its directory, even through symlinks, and is limited in size. It is tested with hostile archives and fuzzed.

**API.** Every request needs a 256-bit random token, compared by hash. Everything listens on localhost by default. If the API is opened to a network, it uses TLS, because the token must not travel in clear text.

**Agents.** Mutual TLS 1.3. Join tokens work once, expire after an hour and prove the server's identity. An agent can only fetch sources, artifacts and secrets of what is assigned to it.

**Secrets.**
- Encrypted with AES-256-GCM. The app and secret name are authenticated, so a value cannot be moved to another app.
- The master key is a separate file. The program refuses to start if others can read it.
- They reach the container through pipes and end up only in its environment. They are never in arguments, labels, files or API answers. The CLI reads them from standard input, so they do not land in the shell history.
- Exact values are replaced by `[REDACTED]` in app output.
- **Builds do not get them**, because their output is stored and shipped.

**User input and shells.** The platform never builds a shell command from input. Git and nft get separate arguments or validated names. The one shell is inside the build container, where it runs the app's own build command.

**On the machine.** The server and proxy run as an unprivileged user with a read-only view of the system. The proxy, which faces visitors, cannot read the master key directory. Volumes and logs lie below a directory that other users cannot enter.

## Known gaps

| Gap | Consequence |
|---|---|
| All containers share one uid range | a process that escaped could touch other containers' files |
| Seccomp is a deny list | unknown dangerous calls are allowed; an allow list would be stronger |
| No AppArmor or SELinux profile | one layer of defence less than Docker |
| Containers can reach each other and the local network | an attacked app can attack its neighbours |
| No limits on disk space or disk bandwidth | one app can fill the disk for all |
| The agent runs as root | a bug in it is a bug with full rights |
| Redaction only finds exact values | a secret printed in Base64, or one shorter than 4 characters, stays visible |
| Any valid token may do everything | no users, no roles; whoever has the token owns the platform |
| No limit on login attempts or request rates | guessing a 256-bit token is hopeless, but flooding is possible |
| Base images are trusted by digest, not by signature | the registry decides what a tag means at the first pull |
| Whoever can push can run code on the machine | intended, but worth remembering |

Whoever reads the master key **and** `state.db` can read all secrets. Backups contain only the second.

## If you find a problem

Open an issue. This project has no users to protect, so a public report is fine.
