# Deploys

## Releases

A release is an artifact, a base image pinned by digest, and the configuration it was built with. Releases have numbers and never change. The last 10 per app are kept, and always the ones in use.

```
queued → building → rolling → succeeded
              └────────┴────→ failed
```

A rollback and a change of secrets skip the build. Deploys of one app run one after another.

## Rolling update

With 2 replicas:

| Step | Old | New | Requests go to |
|---|---|---|---|
| Start | 2 | 0 | old, old |
| One new replica starts and passes its checks for 2 s | 2 | 1 | old, old, new |
| One old replica leaves the routes, finishes its requests, stops | 1 | 1 | old, new |
| Repeat | 0 | 2 | new, new |

An old replica goes only after a new one has proven itself, so there are never fewer healthy replicas than wanted. During a rollout there is one more than usual, so there must be room for it on some machine.

### Why no request is lost

Each step closes one gap:

1. A new replica gets traffic only after its health check passed.
2. An old replica is told to stop only after the proxy has **confirmed** routes without it, not after a guess such as "one second".
3. The proxy counts running requests; the replica stops when the count reaches zero, or after 30 seconds.
4. The app gets SIGTERM and 10 seconds before it is killed.
5. If a connection cannot be opened, the proxy tries another replica.

`TestZeroFailedRequests` in `internal/e2e` sends requests without a pause during a deploy and a rollback across three agents, and accepts no failure.

What this does not cover: an app that crashes while it handles a request loses that request. An app with one replica also has a short overlap instead of a gap, but if it crashes, it is down until its replacement is ready.

## Failure

A release fails when a new replica exits, does not pass its health check within 60 seconds, or cannot be placed within 15 minutes. The new replicas are removed; the old ones were never touched. This is guarantee 1. The reason is shown to whoever pushed, with the app's last output.

If the control plane crashes meanwhile, it finds the deploy in its database and continues. A build whose machine died is started again, up to 3 times.

## Health

- `health: /path` expects a status below 400. Without it, accepting a TCP connection is enough.
- **Starting up:** checked 4 times a second, for up to 60 seconds.
- **Readiness:** 3 failures in a row take the replica out of the routes.
- **Liveness:** 10 failures in a row get it replaced.

## Rollback

`tcloud rollback` returns to the previous release, `tcloud rollback 3` to release 3. It is an ordinary rollout and equally safe.

**Secrets are not part of a release.** A rollback runs old code with current secrets. Otherwise a rollback would bring back a password that was changed because it had leaked.

## Volumes

An app with a volume has one replica and stays on its machine. During a deploy the old and the new version use the volume together for a few seconds. This keeps guarantee 1: the old version runs until the new one has proven itself. An app that locks its data directory cannot be deployed this way.

Deleting an app keeps its volumes on disk, below `/var/lib/tcloud-agent/volumes/<app>`. A new app of the same name on that machine gets them back.
