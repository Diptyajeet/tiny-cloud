#!/bin/sh
# The story shown in the README. It runs real commands against a platform that
# install.sh has just installed. scripts/ci-demo.sh records it.
set -eu
cd "$(mktemp -d)"
say() { printf '\n\033[1;36m# %s\033[0m\n' "$*"; sleep 1.5; }
run() { printf '\033[1;32m$\033[0m %s\n' "$*"; sleep 0.6; sh -c "$*" || true; sleep 1.5; }
cp -r "$1" hello-go && cd hello-go
git init -q && git add . && git commit -qm "First version"

say "A small Go web app with two replicas. Push it."
run "tcloud init"
run "git push tcloud main"
run "curl http://hello-go.localhost:8080"

say "Crash one replica."
run "curl -s -X POST http://hello-go.localhost:8080/crash"
run "tcloud status"
say "The other one still answers, and a replacement is on its way."
run "curl http://hello-go.localhost:8080"
sleep 4
run "tcloud status"

say "Now a bad version: its health check always fails."
sed -i 's/fmt.Fprintln(w, "ok")/http.Error(w, "broken", 500)/' main.go
run "git commit -qam 'Bad version' && tcloud deploy"
say "Rejected. Visitors still get release 1."
run "curl http://hello-go.localhost:8080"
run "tcloud apps"
