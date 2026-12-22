# Live capture: vCenter 9.1.2, what differs from 9.1.1

Pieces of a sanitized read-only walk (`tools/probe/probe.py`) of a lab vCenter
9.1.2 (build 25946533, ESXi 9.1.2 build 25946735), taken 2026-12-22. Only what
differs from [`../9.1.1`](../9.1.1/README.md) and is served by the simulator is
kept. The full walk is not in this repository.

| File | What |
|---|---|
| `00-vimServiceVersions.resp.xml`, `00-vsanServiceVersions.resp.xml` | the version documents, verbatim |
| `entitytypes-added.json` | the `VsanPerfGetSupportedEntityTypes` record 9.1.1 does not have. A wildcard query of it answered empty |
| `capabilities-added.json` | the `VsanGetCapabilities` strings the simulator's 9.1.1 lists do not have, for vCenter and cluster |

The files hold VMware's own version, metric and capability strings only.
