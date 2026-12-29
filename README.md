# vpsmonlib

Shared Linux metric collection for [vpsmon](https://github.com/leodeim/vpsmon) and [vpsagent](https://github.com/vpsmon/vpsagent).

This module reads local system data. It has no HTTP client, Cloud endpoint, credentials, or telemetry uploader. `vpsmon` enables the detailed dashboard collection; `vpsagent` selects only the data needed for Cloud telemetry.

Retained process, container and GPU names own their text rather than keeping
whole command responses alive in history. Evicted history entries release their
details. CPU totals count guest execution once, as part of Linux user/nice time.

Top processes are read from `/proc/<pid>/stat` twice, one second apart, rather
than from `ps`, whose CPU column is a lifetime average. Processes are grouped
by command name with a `count`. CPU is the group's share of whole-host
capacity during that second (0-100, comparable with `cpu_usage`); memory is its
resident share of total RAM, which counts shared pages in each process.

Disk usage probes use two scheduler workers and a fixed budget of 32 outstanding
per-mount calls. Linux `statfs` calls blocked inside the kernel cannot be
canceled; after 100 ms the scheduler moves on while the call retains its slot
until it really returns. This lets healthy mounts continue after stalled calls
without creating unbounded goroutines. Thirty-two distinct permanent stalls
eventually use the full budget, so newer mounts can be omitted until a call
returns. Disk collection reports `complete`, `partial`, or `unavailable` in
`disk_collection_status`; failed probes are omitted rather than reusing old
values as fresh readings.

If no recognized capacity mounts are found, collection is `unavailable`; an
empty disk list does not prove that previously monitored capacity is healthy.

## Containers and services

The `apps` package reads Docker containers and systemd services: state, health, CPU
and memory use, and events such as `crashed`, `deployed` and out-of-memory kills. An
app keeps its key when a deploy replaces its container. The package needs access to
the Docker socket and journal, which is close to root access, so run it in a separate
process with few other rights. `vpsmon` and the `metrics` package do not use it.

It sends only `GET` requests to Docker. Environment variables, commands and all but
four named labels are dropped while reading, whatever their size. Log excerpts are
redacted, bounded and read only when asked for. Redaction is best effort: treat
excerpts as private.

For Docker, call `Apps` once, keep one `Watch` running, and call `Apps` again for
each snapshot. For systemd, call `Events` and then `Services` at each interval;
`Events` reads systemd's own journal messages and was tested on systemd 239 to 255.

The event rules follow recordings of Docker 29 and systemd 255 in `apps/testdata`. To
check them against a real system, use a throwaway Linux machine:

```sh
sudo env VPSMONLIB_INTEGRATION=1 go test ./apps -run Integration
```
