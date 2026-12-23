# Progress

## Environment
- Owner machine: Windows 11, Go 1.27.5, Git 2.46, GitHub CLI signed in
- Docker Desktop: Linux 6.18 (WSL2), cgroup v2, overlayfs. Used only for disposable privileged test containers labelled `tcloud-dev`
- CI: GitHub Actions `ubuntu-24.04`, x86 and ARM

## Phases
- [x] 0 Setup
- [x] 1 Container runtime
- [x] 2 Images and networking
- [x] 3 Builds and git push
- [x] 4 Control plane, scheduler, reconciler, simulator
- [x] 5 Proxy and releases
- [x] 6 Operations
- [x] 7 CLI and install
- [x] 8 Release and demo

## Current task
None. `v0.1.0` is released.

## Known bugs
None known in the program. Limitations are listed in the README.

## Needs owner
Nothing is blocked.

## Morning report

**`v0.1.0` is live:** https://github.com/Diptyajeet/tiny-cloud/releases/tag/v0.1.0

**What works.** `git push` builds and starts Go, Node.js, Python and static apps in containers made by this project's own runtime. Rolling deploys, automatic and manual rollback, restarts, moving apps off dead machines, scaling by hand and by load, encrypted secrets, volumes, backup and restore, HTTPS with a local authority, metrics, installer and uninstaller.

**What was tested**
- CI: 28 jobs, on x86 and ARM, including privileged tests, race detector and three fuzzers of 60 seconds each
- Simulator: 2,000 seeds pass on every push; it finds all 8 bugs that `scripts/mutation-check.py` plants
- 8 end-to-end tests with up to three agents. About 110,000 requests during deploys and rollbacks in one local run of the suite, none failed
- The published Linux files were downloaded, installed, used and removed on fresh x86 and ARM machines, with nothing left behind

**Found and fixed in the final review**
- Stopping a container could wait 5 seconds, because the kernel flushed the whole disk
- A restarting control plane could briefly give the proxy a key and certificate that did not match
- The CLI sent its token along when a server redirected it
- Idle connections of visitors who had left could stay open in the agent
- Secrets of a deleted app could survive a crash at the wrong moment

**Good to know**
- It is a learning project and **not safe for untrusted code**; see `docs/SECURITY.md`
- ACME (real HTTPS certificates) was only tested against a local test server
- The benchmark is one run on a shared GitHub machine
- The first release check failed on Windows because the check used a tool that machine lacks. The program was fine. The check is fixed on `main`; the tag was not moved
- All Docker containers, images and volumes of this project were removed from this computer

**For you:** nothing is required. `docs/STUDY_GUIDE.md` is the best place to start.
