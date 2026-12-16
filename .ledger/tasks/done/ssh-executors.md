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
