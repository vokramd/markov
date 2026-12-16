# Running reviewed workflows over SSH

Only enable SSH for reviewed workflows. A step has the full authority of the
remote login. Host validation catches malformed addresses. The caller still
needs to pin the reviewed bundle, approve fixed targets and operations, and
isolate provider credentials. An SSH identity grants no permission to call a
provider, post comments or merge changes. Keep untrusted data in stdin or
literal arguments and check how the destination program interprets options.

## Operator setup

1. On the runner install OpenSSH client tools. Use your normal account, SSH
   configuration and preverified known_hosts entries for the destination and
   any jump. Load encrypted identities in the local agent and expose its
   SSH_AUTH_SOCK to Markov. Never embed a private key or password in YAML.
2. Configure aliases under Host in the trusted SSH config. For example, a
   reviewed setup might use these synthetic names.

   ```sshconfig
   Host reports
       HostName build.example.invalid
       User reader
       ProxyJump relay
   Host relay
       HostName jump.example.invalid
       User reader
   ```

3. The destination needs a POSIX login shell. For script steps it also needs
   python3 and the requested interpreter. Nothing is installed automatically.
   For direct env requests configure the destination's AcceptEnv explicitly.
4. Run `markov validate examples/ssh.yaml` offline. After review, replace both
   synthetic hosts in a copy with the approved alias, keep the accompanying
   scripts directory, and use `markov run` on the copy.

OpenSSH `ssh -G` resolves each endpoint. Markov uses Go SSH channels for
acknowledged environment requests and exit status. It uses HostName, User,
Port, IdentityFile, IdentitiesOnly, IdentityAgent, UserKnownHostsFile,
GlobalKnownHostsFile, HostKeyAlias, HostKeyAlgorithms, RevokedHostKeys and a
single ProxyJump per alias. Pin the alias with its configured port, for example
`[reports]:2222`. Negotiation uses the pinned key types and configured
algorithms. Revocation checks support public key lists and OpenSSH KRL files
(using `ssh-keygen -Q` and `/dev/stdin`). An unreadable list fails closed. Use
ordinary absolute or ~/ paths without spaces. The Go client uses its own
algorithm support. OpenSSH extensions such as ProxyCommand, KnownHostsCommand,
hardware key providers and comma-separated jumps are outside this transport.
Use a local agent for signing. Both hops use noninteractive public key
authentication and strict host checks. The jump only opens a TCP relay to the
next endpoint. No PTY, credential forwarding, X11, extra tunnels, host
enrollment, multiplexing, reconnect or automatic retry occurs.

## Before scheduling a watcher

Use `ssh_shell_exec` for a watcher that relies on the remote account's
`gh` login. The script child has no HOME, so `gh` cannot reliably locate the
account's stored authentication there. Before the first scheduled run,
obtain approval for a live smoke test and run the exact reviewed step with
the intended runner account, SSH route, command, arguments, working directory,
input and deadlines. Verify authentication and the expected read-only result
without printing credentials. The loopback tests cannot verify that login.

## Data and limits

See [direct command](../reference/step-types.md#ssh_shell_exec) and
[script](../reference/step-types.md#ssh_script_exec) for parameters.
The client opens a fresh connection per item. Start keyed fan-out at
`concurrency: 2`. The step timeout and parent cancellation bound both phases.

Direct commands use the SSH exec request. The login shell sees the command,
working directory and arguments. Script steps send a fixed Python bootstrap
as the command. Its stdin starts with MKV1 and three big-endian unsigned
32-bit lengths, then JSON metadata (64 KiB), script and input (1 MiB each).
The bootstrap requires EOF, writes the script exclusively with mode 0600 in a
private temporary directory, and starts a process group with a minimal PATH
plus allowed environment entries. It supplies stdin separately and kills the
group and removes temporary files on observed completion or timeout.
An abrupt disconnect, host failure or escaped descendant can prevent cleanup.

Frames carry a one-byte stream or status tag and a big-endian 32-bit length.
Chunks are at most 32 KiB. The reader allows 1 MiB of frame headers and
64 KiB of bootstrap diagnostics. These diagnostics are appended to stderr,
count toward the combined limit and never stream as progress. Both executors
charge stdout and stderr together against max_output before reporting
progress. The normal
engine check also counts the final serialized result. SSH parameters are
omitted from step start events and verbose parameter logs. Streaming is
suppressed for stdin, environment entries, secret-marked output or known
secrets in the run. Dispatch checks protect explicitly declared variables
and named secret output paths even for short values. For `secret: true` on
an entire step, only strings of at least eight bytes after trimming enter
the checks. Mark short secrets by path so they cannot reach arguments.
Never put secrets in command text, arguments
or workflow state. The engine checkpoints run variables for resume, so keep
credentials out of variables as well. A program can print its input and its
output may be logged or stored.
No general output redaction is possible.

## Failure handling

A confirmed remote exit remains authoritative if the command closes stdin
early. An unknown outcome always fails, even under `failed_when` or
`ignore_errors` on the step, loop or enclosing workflow call. Check the
destination before resuming.

| Condition | Result |
| --- | --- |
| Invalid parameters, missing pin, changed key, authentication failure or rejected env | Fails before exec. Correct the configuration. |
| Missing python3, interpreter or directory | Fails without installing anything or falling back locally. |
| Confirmed nonzero status, including 255 | Fails with stdout, stderr and exit_code. SSH channel status and framed script status provide independent confirmation. |
| Connection loss, incomplete response, deadline after submission or streaming limit | Fails without partial success. Treat the outcome as unknown. Inspect the remote system before deciding whether a new run is safe. |

## Offline acceptance

Use a Linux account able to run an unprivileged sshd with local TCP listeners,
Go, OpenSSH client/server tools (including ssh-agent, ssh-add and ssh-keygen),
a POSIX shell and Python 3. Run from the repository root.

```sh
make fmt
make vet
make test
go test -race ./pkg/executor -run 'Test(SSH|ShellExec|ScriptExec)'
MARKOV_TEST_SSH=1 go test -count=1 -v ./pkg/engine -run '^TestSSH'
```

CI runs the SSH suite explicitly. The tests create a temporary HOME, isolated
client config, agent, keys, pins, target and relay on 127.0.0.1. They count
starts, break connections and report TCP accept to remote start for twelve
items.
The measurement includes shell startup and file polling. No live destination
or provider access is required.
