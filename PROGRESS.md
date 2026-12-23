# Progress

## Environment
- Owner machine: Windows 11, Go 1.27.5, Git 2.46, GitHub CLI signed in
- Docker Desktop: Linux 6.18 (WSL2), cgroup v2, overlayfs. Used only for disposable privileged test containers labelled `tcloud-dev`
- CI: GitHub Actions `ubuntu-24.04`

## Phases
- [x] 0 Setup
- [x] 1 Container runtime
- [x] 2 Images and networking
- [ ] 3 Builds and git push
- [ ] 4 Control plane, scheduler, reconciler
- [ ] 5 Proxy and releases
- [ ] 6 Operations
- [ ] 7 CLI and install
- [ ] 8 Release and demo

## Current task
Phases 3 to 5 together: agent, API, git receiver, proxy. The reconciler, scheduler and simulator (part of phase 4) are done and pass 2,000 seeds.

## Known bugs
None.

## Needs owner
Nothing yet.
