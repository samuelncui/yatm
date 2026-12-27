# Documentation Rules

How a document is decided, written, updated and checked. [AGENTS.md](../../AGENTS.md#documentation) owns
where each kind of document lives and which documents govern each source path.

## Decision Authority

Within overlapping scope, broader accepted constraints bound narrower descriptions: the repository
engineering rules, the domain invariants and compatibility policy, the architecture overview, area
architecture, operations guides, and finally implementation and tests. A lower level may provide
evidence and implementation detail, but its existence cannot justify complexity or override a broader
decision. When they conflict, update the lower-level documents, code and tests together.

## Update Workflow

1. Establish the intended behavior from the decision authority above, then inspect `CONTEXT.md`, the
   owning document and the implementation. A mismatch is something to resolve, not a reason to
   promote the current implementation into a requirement.
2. Update the implementation, semantic tests, owning architecture document and affected operating
   guide together. Describe the final behavior in present tense; remove the replaced text instead of
   marking it historical, implemented or superseded.
3. Record a design the developer decided before its implementation in the owning architecture
   document, beside the behavior it changes, under its own heading whose first paragraph is
   `**Decided, not implemented.**` followed by a link to [TODO](../../TODO.md); the TODO item that
   tracks the work links to that heading. The section states the decided behavior, its constraints
   and what it replaces; step-by-step plans stay in the Issue or pull request. Recording a decision
   does not by itself authorize an API, entity or storage change. The implementation rewrites the
   section as current behavior, removes the marker and the TODO item, and deletes the replaced text
   in the same change.
4. Keep unsettled implementation designs in a PR or Issue. Public studies may evaluate alternatives
   in `docs/research/`, with evidence, assumptions and remaining proof clearly identified. After
   implementation, update the current architecture and link to research for supporting evidence.
   Update or remove invalidated research conclusions instead of accumulating superseded studies.
5. Keep implementation detail only when callers or maintainers must know it to use the module
   correctly. Function names, CSS placement, one measurement, one candidate checksum and step-by-step
   development history belong in code, tests or verification output.
6. Keep repository documentation self-contained. Every repository-relative link or file reference
   must resolve to a tracked file, or to a new file committed in the same change; external references
   use stable public URLs. Private notes, ignored artifacts and machine-local paths are never sources
   for repository documentation.
7. Before delivery, run `make check` or at minimum `node dev/check-documents.mjs` and
   `git diff --check`. The document check enforces the placement and index rules of
   [AGENTS.md](../../AGENTS.md#documentation), valid relative links, the absence of
   private/history references, and commands without comments in the fenced shell blocks of the README and
   the user guides: users paste them, and an interactive zsh runs a comment as a command. Say it in the
   text around the block.

A research study states its objective, the source versions it studied, confirmed findings, community
observations, unresolved questions and criteria for evaluating possible approaches. It describes the
current state of knowledge; it does not establish implemented behavior or authorize experiments and
production changes. For research, use official specifications and source code together with relevant original community
reports and maintainer responses. Record what was observed, what was actually resolved and which
explanations remain hypotheses; a forum's resolved label alone is not evidence of a verified fix.
Use stable public citations and concise summaries. Keep credentials, local paths, device identifiers,
private host details and raw logs out of public studies; include only the technical context needed
to assess the evidence. Hardware measurements establish the tested configuration's behavior, while
general guarantees require an applicable specification or other evidence with a defined scope.
