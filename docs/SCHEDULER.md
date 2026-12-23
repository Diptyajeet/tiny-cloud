# Scheduler, reconciler and simulator

## Scheduler: where?

`scheduler.Place` is a short pure function. It gets machines and a request and returns a name.

1. **Filter:** drop machines without enough free memory and CPU. An app with a volume only fits the machine that holds it.
2. **Score:** prefer the machine with the fewest replicas of the same app, so that losing one machine hurts least. Then the one with the most capacity left, measured by its scarcer resource. Then the lowest name, so that the answer is always the same.

Free memory is total memory minus everything assigned, **including containers that are still stopping**. Memory counts as free only after the agent has confirmed that the container is gone. This is how guarantee 8 holds: a slow stop cannot lead to overcommitment.

## Reconciler: what next?

`reconcile.Controller` compares what should run with what does run. `Step` is called five times a second and does the same things in the same order:

1. `checkNodes`: machines silent for 15 seconds are dead, and their replicas are lost.
2. `checkInstances`: replicas that exited, stopped answering or never became healthy are stopped.
3. `advanceDeploy`: moves the oldest unfinished deploy of each app forward.
4. `autoscale`: adjusts the wanted number of replicas.
5. `converge`: starts missing replicas and drains surplus ones.
6. `drain`, `updateRoutes`: hand traffic over before stopping anything.

It is **level-triggered**: it looks at the current state, not at events. A missed event does not matter, and running it on a correct system changes nothing (guarantee 4).

**Crash loops.** The pause before a restart starts at 1 second and doubles up to a minute. A random part keeps apps that crashed together from restarting together. A minute of health resets it.

**Dead machine or broken cable?** The control plane cannot tell. It starts replacements, so for a while more replicas than wanted may run. When the machine returns, it is told to stop the old ones. Apps with volumes are the exception: they are never moved, because two copies writing to different data would be worse than waiting.

**Autoscaling.** The wanted number is `healthy replicas × load ÷ target`, as in Kubernetes. Deviations up to 10% are ignored. Growing waits 30 seconds after the last change and shrinking 3 minutes.

## No I/O

The controller never reads a clock, opens a socket or writes a file. Time and random numbers are passed in. `internal/api` persists its state after every change and before anybody is told about it.

## Simulator: is it right?

`internal/sim` runs this same controller against simulated machines. Time is virtual, so ten minutes pass in milliseconds. One seed decides everything: apps, deploys, defects and faults.

- **Faults:** machines crash and return; messages are delayed, lost or repeated; the control plane restarts and continues from its last saved state.
- **Checked all the time:** no machine holds or is assigned more memory than it has; a stopped container does not return; no container is forgotten; an accepted deploy does not disappear; a defective version never becomes the stable release.
- **Checked at the end:** faults stop, and everything has to reach the desired state. After that, no step may change anything.
- One seed in four has no faults. There two more checks apply: an app that has been reachable always has at least one routed replica, and no healthy replica is stopped while the proxy still routes to it.

Run 2,000 seeds, or replay one:

```sh
go test ./internal/sim -run TestSeeds -args -seeds=2000
go test ./internal/sim -run TestSeeds -v -args -seed=17
```

A failing seed prints the exact command to replay it, and its history.

**Who tests the tests?** `scripts/mutation-check.py` plants eight bugs in copies of the code, for example "ignore the proxy's confirmation", and expects the simulator to find each one.
