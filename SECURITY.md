# Security policy

SlopenSearch is experimental software. The default listener accepts unauthenticated
HTTP requests. Use the [single-node deployment guide](docs/single-node.md) to configure
HTTPS and Basic Auth. Both servers store state on disk by default and support an opt-in
in-memory mode.

Things we do treat as security issues: a request that crashes the server, makes it
consume unbounded memory or CPU, or reads or writes outside its own data.

Please report them privately through GitHub's
[private vulnerability reporting](../../security/advisories/new) instead of a public issue.
Only the latest commit on `main` is supported.
