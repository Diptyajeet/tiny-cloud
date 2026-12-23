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
- [ ] 8 Release and demo

## Current task
Tag `v0.1.0` once CI is green, then check the published release.

## Known bugs
None known. Limitations are listed in the README.

## Needs owner
Nothing.
