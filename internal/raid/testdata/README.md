# Test data of the raid package

All files in this directory are synthetic. They were written from knowledge of
the output formats of the tools. They are not copies of the output of a real
server. Serial numbers, SAS addresses and WWIDs are made up.

| File | Command | Content |
| --- | --- | --- |
| `ssacli-status-one.txt` | `ssacli ctrl all show status` | One Gen10 controller, all OK |
| `ssacli-config-one.txt` | `ssacli ctrl all show config` | One Gen10 controller, two arrays, all OK |
| `ssacli-status-two.txt` | `ssacli ctrl all show status` | Two controllers. The first controller has a `Permanently Disabled` cache and a `Failed (Replace Batteries/Capacitors)` battery. The second controller has no battery and a `Temporarily Disabled` cache. Both have a `Cache Status Details` line. |
| `ssacli-config-two.txt` | `ssacli ctrl all show config` | Two controllers: a degraded RAID 1 with a failed drive, a RAID 5 that recovers with a rebuilding drive and a predictive failure, an unassigned drive, and a spare |
| `storcli-cachevault.json` | `storcli64 /call show all J nolog` | One controller (`Controller` is a number) with a CacheVault, an `Optl`, a `Dgrd` and a `Rec` virtual drive, `Onln`, `Rbld` and `UGood` drives |
| `storcli-bbu.json` | `storcli64 /call show all J nolog` | Two controllers (`Controller` is a string). The first has a BBU and an `Offln` drive. The second has no battery and drives without an enclosure. |
| `mixed.golden` | | The expected samples of `TestReadMixedHost`. Run `go test ./internal/raid -run TestReadMixedHost -update` to write it again. |

Before a release, compare these files with the output of real tools.
