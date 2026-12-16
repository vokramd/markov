# Concurrent template creation races in fan-out

The SSH review regression for concurrent failed_when evaluation exposed a
write/write race in the shared Pongo2 TemplateSet. All compilation entry
points set firstTemplateCreated. The vendored patch uses atomic operations
for that flag, preserving the requirement to configure bans before use.

Reproduce with `go test -race ./pkg/template -run TestConcurrentEvalBool`.
The loopback TestSSHKeyedFanout also exercises this path.
