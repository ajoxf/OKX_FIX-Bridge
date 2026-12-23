# Local patches to quickfixgo v0.9.13

This directory is quickfixgo v0.9.13 (github.com/quickfixgo/quickfix),
packages used by okx-fix-bridge only, tests removed, under its original
licence (LICENSE: "This product includes software developed by
quickfixengine.org (http://www.quickfixengine.org/)."). It is wired in with
a `replace` line in the bridge's go.mod.

Patches (search for "okx-fix-bridge patch"):

1. `connection.go`, `acceptor.go`, `initiator.go`: the outbound channel
   between a session and its socket writer is buffered (`OutChanCapacity`,
   1024) instead of unbuffered. Upstream's non-blocking send plus immediate
   retry makes the session loop spin at full CPU whenever the writer is in a
   socket write, which capped the bridge's throughput. Upstream main has the
   same code as of December 2026.

To upgrade quickfixgo: replace these files with the new release's, re-apply
the patch, and run `make check` and `go run ./cmd/loadtest`.
