# ADR 0167: Require a hard memory budget for indexing

`GOMEMLIMIT` is a garbage collector target, not a safety boundary. It cannot
limit LadybugDB's native allocations or the memory of a language server.
A worker count cannot bound either one. ADR 0140 remains an optimization.

Before reading projects or starting analyzers, `index` and `index --full`
require an OS-enforced budget of at most 2 GiB for the process tree. The MCP,
daemon and watcher rebuild paths invoke the same CLI child. Serving an existing
generation does not install a limit on the query server. Flags and help can
still be read without indexing privileges.

On Linux the boundary is a cgroup v2 with a hard memory ceiling and no swap.
On Windows it is a Job Object with an aggregate committed-memory limit and no
permission for children to break away. Limits are per pass, not a reservation
or a machine-wide limit for simultaneous passes, unrelated services or tests.
A repository that needs more memory may no longer fit.

On Linux, pages charged before a running process moves to a new scope can remain
charged to its old cgroup. The new scope therefore does not account for that
startup memory. Starting the process inside the limited scope also bounds it.
An existing OOM group is checked for other processes before reuse, but its
membership and limits can change afterwards. A launcher-controlled scope is
needed when those settings must remain isolated for the entire pass.

The canonical writer uses a 256 MiB buffer pool instead of sizing it from
host RAM. Its staging CSVs share the candidate graph's filesystem, avoiding
tmpfs charges from the system temporary directory only when that filesystem is
not itself tmpfs. Neither change replaces the kernel limit.

Fail closed when the boundary is unavailable. In particular macOS does not
have a supported process-tree limiter in this build. Index in a supported
Linux environment instead; there is no flag to run an unprotected pass.
