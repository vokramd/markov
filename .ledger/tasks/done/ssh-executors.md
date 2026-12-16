# Task: Run reviewed shell and script steps over SSH

## Goal

Add independent SSH connections for direct commands and bounded Python-bootstrapped
scripts. Preserve local executors and ordinary engine iteration and output limits.

## Acceptance criteria

Validate static and rendered parameters, enforce pinned public-key authentication
on each hop, fail closed on incomplete execution, document operator authority and
exercise both paths with disposable loopback fixtures only.

## Evidence

Implemented against 718f611. See [the operator guide](../../../docs/guides/ssh.md)
and [example](../../../examples/ssh.yaml). OpenSSH resolves aliases and pins.
Go SSH channels confirm environment requests and distinguish exit 255 from
lost status. Workflow key and trust file overrides remain disabled.

Formatting, vet, full tests, normal and static builds, CLI validation, focused
race tests and all opt-in SSH fixtures passed. The OpenShell mode test expects
umask 022. Disabled VCS stamping for the worktree's nested codify build.
Twelve fresh loopback connections at concurrency two recorded twelve starts,
one correctly attributed drop and a median 31.8 ms from TCP accept to remote
start including shell startup and polling. No live destinations or providers
were used. Image builds and deployment remain outside this acceptance run.

## PR 9 review

Unknown submissions bypass failure overrides, including nested calls, repeats
and fan-out. Secret membership is independent of display masking. Confirmed
status survives early stdin closure. Pin selection respects ports and
configured algorithms, and both hops check revocation lists. Bootstrap
diagnostics count toward the combined cap. CI runs the isolated suite with
a positive forwarding control.

The full suite, vet, formatting, static build and example validation passed.
Two focused race passes covered templates, secrets, SSH, and local executors
after fixing the [concurrent template flag](../../bugs/fixed/concurrent-template-creation.md).
The final twelve-item loopback run measured 26.4 ms median from TCP accept
to remote start. The last item disconnected and stayed failed. Live watcher
verification requires separate approval before scheduling.

## B1 re-check

Whole-output secret registration now uses the display threshold so status
codes and short metadata cannot block unrelated SSH arguments. Explicit
secret variables and named output paths retain short-value protection.
TestSecretWholeOutputSkipsIncidentalScalars failed on ddaa866 and passed
after the fix. Formatting, vet, the full suite and focused race tests with
disposable loopback SSH passed.
