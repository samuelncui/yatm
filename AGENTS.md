# Repository Working Guide

## Working Principles

- Keep changes minimal, follow the surrounding code, and apply KISS. Reuse an existing capability when it directly satisfies the demonstrated requirement; replace or delete it when carrying it is more complex than the direct solution.
- Before changing code, investigate existing capabilities and business semantics. Add functionality only for a demonstrated gap. A narrower architecture document, test or current implementation may explain a mechanism, but its existence cannot justify that mechanism or override a broader project constraint.
- Preserve existing user-visible capabilities unless the developer explicitly authorizes their removal or reduction. Permission to refactor, optimize, replace an API or change an implementation does not authorize dropping its capabilities. Distinguish removing implicit work from removing the corresponding explicit user action.
- Keep branches shallow, prefer early returns, and evaluate a decision once per flow. Add a helper or package only when it gives a current invariant one owner or materially reduces present complexity or duplication. Multiple callers are evidence, not a sufficient reason by themselves; a hypothetical future caller or a document-defined boundary is not sufficient.
- Count the I/O of every pass over originals or Media at full archive scale before adding it. Originals and Media can hold tens of terabytes, so one avoidable extra read costs days and keeps the system busy meanwhile. Derive hashes, checksums and other facts from bytes already being read, and state each pass a design makes with its duration at that scale.
- Add a Job kind with caution: only for work that needs a Job's durable lifecycle, and only with explicit developer authorization. Prefer extending an existing request or operation.
- Before changing how a failed or finished Job's work is recreated or retried, read the [Job lifecycle](docs/architecture/jobs.md#shared-lifecycle); it owns that boundary.
- Do not invent domain concepts, terms or domain-bearing UI labels. [CONTEXT](CONTEXT.md) owns the vocabulary and it is closed: each entry names the words to avoid, and adding a concept, renaming one, or coining a parallel word in code, UI copy or documentation needs explicit developer authorization. Prefer the existing word; when nothing fits, say so instead of naming something new.
- Prototype a design in the real frontend with a mocked backend, not in separate mockups. When the developer compares alternatives, give each the same scenarios, data, fidelity and criteria, show only the screens that change beside a current-product baseline, and keep the recommendation apart from the comparison.
- Follow the supported operating model in the [architecture overview](docs/architecture/overview.md#supported-operating-model). Defensive behavior for an unsupported situation is not a user-visible capability: remove its code, tests and lower-level documentation when the supporting requirement is absent.
- Write source, comments, documentation, changelogs, commit messages, and release notes in English.
- Write every error text that a user can see under the [error message rules](docs/architecture/contracts.md#error-messages).
- Keep this public repository self-contained; do not reference or depend on private source repositories.
- Configured Tape scripts are user-owned adapters: an incompatible change to them needs explicit developer authorization, even before the stable release. The [Tape script contract](docs/architecture/tape.md#tape-script-compatibility) owns what must be preserved.

## Repository Layout

Choose a file's owner before adding it. Use the following locations; the [development guide](docs/development/testing.md#repository-layout-and-entrypoints) owns commands and output overrides.

| Location | Owns |
| --- | --- |
| Repository root | Project metadata, concise confirmed pending work in `TODO.md`, root Go module, Makefile, configuration example and public installer entrypoint |
| `cmd/` | Go program entrypoints |
| `internal/` | Go implementation packages and their tests; preserve business-domain boundaries |
| `entity/` | Current protobuf sources, generated Go code, protocol helpers and their generator; TypeScript outputs stay in `frontend/src/entity/` |
| `frontend/` | Frontend source, configuration and tests; dedicated scripts belong in `frontend/scripts/` |
| `previewworker/` | Independent native-helper module; build recipes, dependency patches and source-packaging tools belong in `previewworker/build/` |
| `scripts/` | Runtime Tape, Disc and Volume adapters only |
| `build/backend/`, `build/release/` | Backend compilation/toolchain setup and cross-project release assembly/validation, respectively; source files only |
| `dev/` | Cross-project development orchestration, including code generation, Demo and shared checks |
| `e2e/` | Integration acceptance, its fixtures and optional LTFS file-backend adapters |
| `docs/`, `licenses/` | Documentation placed under [Documentation](#documentation), and distributed dependency notices |
| `output/` | Ignored build results and verification logs; final release archives and checksums belong in `output/releases/` |

- Do not add loose development scripts, archives or experimental Go packages at the root. Do not put build, release, Demo or test tools in runtime `scripts/`.
- Extend the existing owner's directory before introducing a new top-level directory, module or workspace tool. A new ownership boundary needs a concrete consumer and an updated layout rule in the same change.
- Keep tests beside their implementation and reusable fixtures in the owning test area. Never hide maintained tests with a blanket ignore rule such as `tests/`; private experiments and prototypes stay outside tracked source.
- Keep throwaway Go experiment and test sources outside the checkout. Git-ignored directories such as `output/` still enter `go test ./...` unless they are a separate module or excluded by Go's own directory rules; keep verification logs there, not loose experimental Go packages.
- Keep generated output separate from hand-maintained tooling. Preserve tool-native ignored output such as `frontend/dist/`; never store build output in `build/` or mix it with source. Do not hand-edit generated code or bundles.
- Treat source layout and installed package layout separately. For a move, update imports, generators, tests, Makefile/CI, packaging inputs and documentation links together; verify both direct invocation and packaged consumers.

## Documentation

Every maintained fact has one owner; other documents link to it instead of restating it. This section owns where each kind of document lives and which documents govern each source path. The [documentation rules](docs/development/documentation.md) own how a document is decided, written, updated and checked.

| Location | Owns | Does not own |
| --- | --- | --- |
| Root `README.md` | Released product introduction, quick start and documentation entry points | Development status, architecture detail or repeated runbooks |
| Root `CONTEXT.md` | Domain vocabulary and core domain invariants | Schemas, algorithms, task notes or UI layout |
| Root `AGENTS.md` | Contributor rules, safety gates, repository and documentation layout, the governing documents of each source path, and required verification | Product or architecture contracts |
| Root `TODO.md` | Concise confirmed pending work with source Issue links or a link to the decided design it tracks | Detailed designs, implemented behavior or completed-work history |
| `docs/README.md` | Developer entry, the index of every document under `docs/` outside `docs/architecture/` and of the component guides, and the pre-stable compatibility policy | Daily-use instructions or documentation rules |
| `docs/operations/index.md` | User entry for installation, configuration and operation | Architecture, contributor rules or test procedures |
| `docs/architecture/` | Current implemented behavior, module interfaces, invariants and durable constraints; decided designs not yet implemented, each in a marked section | Proposals, implementation plans, acceptance transcripts or superseded behavior |
| `docs/operations/` | Packaged user guides: current setup, migration, configuration, use and maintenance | Domain definitions, architecture specifications, test procedures or measurement results |
| `docs/development/` | Contributor procedures: documentation rules, code layout, checks, E2E, performance and the Demo | Release gates, user procedures or product contracts |
| `docs/release/` | Maintainer release procedures: SOP, builds, package acceptance, the physical Tape gate and physical measurements | Contributor checks, user procedures or measurement research |
| `docs/research/` | Public technical studies, evidence, limitations and evaluation of possible approaches | Product guarantees, implementation backlogs, private incident reports or raw acceptance logs |
| `.agents/skills/yatm/` | Installed agent operating and safety instructions | Human-facing architecture or change history |
| Component `README.md` files | Commands and usage local to that component, such as `frontend/` conventions | Product behavior owned by `docs/` |

- Detailed implementation plans belong in an Issue or pull request, published change notes in GitHub Releases, and raw acceptance logs, checksums, measurements, screenshots and host-specific reports in CI artifacts. The repository has no documentation archive, ADR archive or redirect stubs; Git retains deleted text and rationale, and completed TODO items are removed.
- The packaged user guides and the CLI Skill say what the reader has to do or will see, and link to the
  document that owns the rule behind it instead of restating it.
- Use English Markdown, short topic-based kebab-case filenames and repository-relative links; architecture filenames are version-independent. Add a document only for a distinct owner that no existing document expresses clearly, and index it in the same change: an architecture document in the Governing Documents table, any other in `docs/README.md`.

### Governing Documents

Before changing a file, read [CONTEXT](CONTEXT.md), every `README.md` in a directory that contains the file, and the documents of every row below whose source path contains the file; a link to a heading means at least that section. Before adding a Go type, file, test or package, also read [code layout](docs/development/code-layout.md); before changing a module boundary, a dependency between modules or a flow that crosses modules, read the [architecture overview](docs/architecture/overview.md); before changing any document, read the [documentation rules](docs/development/documentation.md). Record a confirmed constraint or behavior during the task, not only in the final response, in the governing document whose opening scope covers it; terminology belongs to CONTEXT under the vocabulary rule above. A new source path that no row covers gets a row in the same change.

| Source | Governing documents |
| --- | --- |
| `internal/library/` | [Library](docs/architecture/library.md), [Media series](docs/architecture/media-series.md), [Persistence](docs/architecture/persistence.md), [Jobs](docs/architecture/jobs.md), [Archive](docs/architecture/archive.md), [Restore](docs/architecture/restore.md), [Scan](docs/architecture/scan.md), [File operations](docs/architecture/file-operations.md), [Interface contracts](docs/architecture/contracts.md), [APIs and services](docs/architecture/api.md), [Library and Volumes](docs/operations/library.md), [Locations](docs/operations/locations.md), [Archive, Restore and Scan](docs/operations/jobs.md) |
| `internal/files/`, `internal/treeops/` | [File operations](docs/architecture/file-operations.md), [Library](docs/architecture/library.md), [Persistence](docs/architecture/persistence.md), [Interface contracts](docs/architecture/contracts.md), [APIs and services](docs/architecture/api.md), [Library and Volumes](docs/operations/library.md), [Locations](docs/operations/locations.md) |
| `internal/executor/` | [Jobs](docs/architecture/jobs.md), [Persistence](docs/architecture/persistence.md), [Archive](docs/architecture/archive.md), [Restore](docs/architecture/restore.md), [Media series](docs/architecture/media-series.md), [Calibration](docs/architecture/calibration.md), [File operations](docs/architecture/file-operations.md), [APIs and services](docs/architecture/api.md), [Library](docs/architecture/library.md), [Media and file I/O](docs/architecture/media-io.md), [Devices](docs/architecture/devices.md), [Archive, Restore and Scan](docs/operations/jobs.md) |
| `internal/executor/scan/` | [Scan](docs/architecture/scan.md), [Preview storage](docs/architecture/preview.md) |
| `internal/executor/calibration/` | [Tape read planning](docs/architecture/read-planning.md), [Settings](docs/architecture/settings.md), [Faster Restores with Auto read order](docs/operations/read-order.md#calibration) |
| `internal/media/`, `internal/compression/` | [Media and file I/O](docs/architecture/media-io.md), [Tape formats](docs/architecture/tape-formats.md), [Media series](docs/architecture/media-series.md), [Tape read planning](docs/architecture/read-planning.md), [Devices and Tape operations](docs/operations/devices.md) |
| `internal/transfer/`, `internal/fileio/` | [Media and file I/O](docs/architecture/media-io.md) |
| `internal/parity/` | [Media series](docs/architecture/media-series.md) |
| `internal/device/` | [Devices](docs/architecture/devices.md), [Tape](docs/architecture/tape.md), [Devices and Tape operations](docs/operations/devices.md) |
| `internal/lto/` | [Tape](docs/architecture/tape.md#lto-formats), [Tape read planning](docs/architecture/read-planning.md), [Tape scripts](docs/operations/tape-scripts.md) |
| `internal/device/tape/` | [Tape](docs/architecture/tape.md), [Tape read planning](docs/architecture/read-planning.md), [Faster Restores with Auto read order](docs/operations/read-order.md) |
| `scripts/` | [Devices](docs/architecture/devices.md), [Tape scripts](docs/operations/tape-scripts.md) |
| `scripts/tape/` | [Tape](docs/architecture/tape.md) |
| `cmd/lto-info/` | [Tape scripts](docs/operations/tape-scripts.md) |
| `internal/apis/` | [APIs and services](docs/architecture/api.md), [Interface contracts](docs/architecture/contracts.md), [File operations](docs/architecture/file-operations.md#source-read-contract), [Jobs](docs/architecture/jobs.md#job-log), [Devices](docs/architecture/devices.md#device-discovery) |
| `entity/` | [Interface contracts](docs/architecture/contracts.md), [Library](docs/architecture/library.md), [APIs and services](docs/architecture/api.md), [Settings](docs/architecture/settings.md), [Media targets](docs/architecture/jobs.md#media-targets), [Device discovery](docs/architecture/devices.md#device-discovery) |
| `internal/server/`, `cmd/httpd/` | [Architecture overview](docs/architecture/overview.md), [APIs and services](docs/architecture/api.md) |
| `internal/config/`, `config.example.yaml` | [Architecture overview](docs/architecture/overview.md), [Installation and service configuration](docs/operations/install.md) |
| `internal/settings/` | [Settings](docs/architecture/settings.md), [Persistence](docs/architecture/persistence.md), [APIs and services](docs/architecture/api.md), [Jobs](docs/architecture/jobs.md), [Calibration](docs/architecture/calibration.md), [Tape read planning](docs/architecture/read-planning.md), [Devices and Tape operations](docs/operations/devices.md), [Faster Restores with Auto read order](docs/operations/read-order.md), [Tape formats](docs/architecture/tape-formats.md) |
| `internal/resource/`, `internal/dataformat/` | [Persistence](docs/architecture/persistence.md) |
| `internal/migrate/`, `cmd/migrate/` | [Persistence](docs/architecture/persistence.md), [Upgrade from v0.1.x](docs/operations/migration.md), [Offline migration](docs/operations/offline-migration.md) |
| `cmd/export-library/` | [Persistence](docs/architecture/persistence.md), [Command-line reference](docs/operations/cli.md) |
| `internal/ignore/` | [Library](docs/architecture/library.md), [Library and Volumes](docs/operations/library.md) |
| `internal/preview/`, `internal/previewprotocol/`, `previewworker/` | [Preview storage](docs/architecture/preview.md), [Scan](docs/architecture/scan.md) |
| `internal/usertext/` | [Interface contracts](docs/architecture/contracts.md#error-messages) |
| `internal/tools/`, `internal/buildinfo/` | [Architecture overview](docs/architecture/overview.md) |
| `cmd/yatm-cli/` | [Interface contracts](docs/architecture/contracts.md), [Command-line reference](docs/operations/cli.md), [CLI coverage and Skill](docs/development/testing.md#cli-coverage-and-skill) |
| `frontend/` | [User interface](docs/architecture/ui.md), [Visual design](docs/architecture/visual-design.md), [APIs and services](docs/architecture/api.md), [Interface contracts](docs/architecture/contracts.md) |
| `cmd/demo/`, `internal/demo/` | [Local Demo](docs/development/demo.md) |
| `e2e/` | [Automated E2E](docs/development/e2e-test.md), [Package acceptance](docs/release/package-acceptance.md), [Physical Tape E2E](docs/release/physical-tape-e2e.md), [Physical Tape host runbook](docs/release/physical-tape-runbook.md), [Physical tar acceptance](docs/release/physical-tar-acceptance.md), [Physical Tape measurements](docs/release/physical-measurements.md) |
| `dev/` | [Development checks](docs/development/testing.md), [Documentation rules](docs/development/documentation.md), [Performance acceptance](docs/development/performance.md), [Local Demo](docs/development/demo.md), [Interface contracts](docs/architecture/contracts.md) |
| `Makefile`, `go.mod`, `go.sum` | [Development checks](docs/development/testing.md) |
| `.github/` | [Development checks](docs/development/testing.md), [Performance acceptance](docs/development/performance.md), [Release SOP](docs/release/release.md) |
| `build/` | [Release SOP](docs/release/release.md) |
| `install-release.sh` | [Installation and service configuration](docs/operations/install.md), [Upgrade a v1 installation](docs/operations/upgrade.md), [Release SOP](docs/release/release.md) |

## Verification

Use existing verification entrypoints first and maintain recurring checks with the implementation under the [test maintenance policy](docs/development/testing.md#test-maintenance). Choose affected checks during development/review under [Check Scope and Reuse](docs/development/testing.md#check-scope-and-reuse) and retain unaffected evidence under [Evidence Reuse](docs/release/release.md#evidence-reuse); reserve full verification for final integration/release. Performance-sensitive changes follow [Performance Acceptance](docs/development/performance.md#performance-acceptance).

- Prefer offline replay of recorded physical measurements over new physical Tape runs.
- Start a physical acceptance listed in `TODO.md` only after the developer reports that its hardware is available; until then do not propose it or ask about it.
- Physical Tape test briefs leave every option at its documented product default unless the test is about that option. Do not copy explicit values from earlier runs. For timed runs, avoid bulk hashing or deletion right before the timed Job and record the host's dirty-page limits and ZFS ARC size.

## Delivery and Authorization

- Obtain explicit developer authorization before changing API contracts, entity definitions or database structure/storage semantics. This includes additions, removals, renames, field types, defaults, observable behavior, relationships, tables, indexes, constraints, migrations and data-format changes.
- Present the affected contracts/models, proposed changes, consumer impact and compatibility/migration implications for approval before implementation or regeneration. A general feature, refactor or performance request is not authorization for these changes; approval of a plan that explicitly specifies them is sufficient within that scope.
- Until the first v1 Beta release, follow the [pre-stable compatibility policy](docs/README.md#pre-stable-compatibility): no compatibility layers, upgrade conversions or version bumps between Alpha builds, while the supported `v0.1.x` migration/import path is preserved. The authorization requirement above still applies.
- The tar Tape format has no deployed Media. Change tar contracts, profiles, settings and on-tape behavior without migration or a legacy read path, and do not ask whether earlier tar Media must stay readable. LTFS Media and the `v0.1.x` path keep their compatibility.
- Read-only investigation and clearly labeled Draft proposals may precede approval. Database data modifications require authorization for the specific operation; ordinary writes within an explicitly requested business operation do not authorize schema or model changes.
- Keep commits single-purpose and exclude temporary files, local configuration, backups, generated test data, and obsolete implementations.
- For every release request, execute the [Release SOP](docs/release/release.md#release-sop), including content/consumer/documentation review and `make release-check` before candidate assembly. Report required checks that remain unrun; source checks do not replace exact-package acceptance or publication approval.
- Update the bundled [CLI Skill](.agents/skills/yatm/SKILL.md) in the same commit as any CLI command, flag, output or safety rule it describes; the [CLI coverage and Skill rule](docs/development/testing.md#cli-coverage-and-skill) owns that rule.
