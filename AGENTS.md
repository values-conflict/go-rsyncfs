Project goals can be found in `goals.md`
API design (exported surface) is in `api-design.md`
The ledger of ported upstream regression tests and the upstream release-update workflow are in `upstream-ports.md`
Work should be *grounded* by re-reading the goals and api-design.md before every task / session

This repo follows [tianonfmt](https://github.com/values-conflict/tianonfmt) in Cute/Lenient mode throughout -- read the tianonfmt docs before writing any file.

Project-specific Go coding standards are in `coding-standards-go.md`

Upstream (pinned to the most recent commit checked for upstream compatibility) is in a submodule at `.upstream` (suitable for `git -C .upstream grep ...`, etc) -- inside `.upstream/old_versions` there are a bunch of upstream-maintained static builds of rsync versions targeting different protocol versions (see `.upstream/old_versions/binaries.json` for which binary prefers which protocol version)

There is a definitive protocol reference in `protocol.md`, verified against the upstream source tree -- when ambiguous or too light on details, fall back on reading the upstream sources, and proactively update `protocol.md` so it remains a complete and functional reference

`protocol.md` should always read as a current, up-to-date reference for the upstream protocol -- no implementation status notes, no "current scope", no "TODO" callouts.  It describes the protocol, not our progress.

`upstream-ports.md` should always read as the current ledger at the pinned upstream version -- which tests are ported, which are skipped, and why, as if that state had always been this way.  Avoid language like "added", "newly ported", "previously skipped", "updated to", or "as of" that reads as a retroactive correction.

For now, we don't care about backwards compatibility for consumers of our API/library -- if an API, description, documentation, etc needs to change, it should just change.  We care about upstream compatibility/correctness above all.
