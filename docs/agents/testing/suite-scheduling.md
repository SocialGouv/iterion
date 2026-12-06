# E2E scheduling — distinguish a slow suite from a stuck case

A package-wide timeout names the cases active at the cut, not its cause.
Use `go test -json` and inspect `run`, `pause`, `cont`, `pass` and `Elapsed`
metadata before blaming the last case. Keep raw test output out of reports.

In [#4138](https://github.com/SocialGouv/iterion/pull/4138), two 1200s cuts
showed active children only 0–7s old and many tests waiting on `t.Parallel`.
The 49 sequential prod-watch edge/mode cases consumed 166s before releasing
the parallel backlog. Three unchanged cases measured 22.79s serial versus
8.63s in the existing bounded pool. This proves avoidable serialization,
not that every package timeout has that cause.

Those cases now call `t.Parallel()` before constructing fixtures or reading
time. Each owns its compiled workflow, TempDir and HTTP harness; no case
mutates process environment or working directory. Keep that isolation when
extending the helpers. The existing E2E pool cap still governs concurrency;
the change removes no scenario, seed, assertion or timeout. A complete gate
must qualify the result; a small timing probe alone does not close it.
