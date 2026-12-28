# Visual design

Status: Current v1 development architecture.

How the browser application looks: its principles, and the text size, spacing, shape and colour that
each element takes. The [user interface](ui.md) owns what the pages contain, how they behave and how
they are worded, and the [frontend guide](../../frontend/README.md#state-and-styling) owns which file
holds a style. The [application theme](../../frontend/src/theme.ts) carries these values into the code.

## Principles

- **A quiet tool for dense lists.** Names, sizes and states carry the page. Surfaces that lie on it have
  a thin border and no shadow; only a dialog or a menu, which lies above it, casts one.
- **The same thing looks the same everywhere.** An element takes the look of its role below. A new look
  starts as a role here, not as a value on one page.
- **Few steps, far apart.** Text sizes and gaps come from the scales below. Two values that are nearly
  equal read as a mistake, so 13 px beside 14 px or 10 px beside 12 px does not occur.
- **Edges line up.** What stands in one column starts at one line, and what stands in one row shares one
  centre or baseline. Alignment and gaps group things before borders do.
- **The parent sets the gap.** A page, card, form or dialog spaces its children evenly; a child brings no
  outer margin of its own, so the same field or notice fits anywhere.
- **Colour has a meaning.** Blue is an action, a selection or running work; green, amber and red are
  states. A state always has words or a shape too.

## Text

One family with two weights, in five sizes. The theme variant is the name of the role in the code.

| Role | Size/line (px) | Weight | Variant | Used for |
| --- | --- | --- | --- | --- |
| Page title | 24/32 | 650 | `h5` | The one heading of a page |
| Dialog title | 18/24 | 650 | `h6` | The heading of a dialog |
| Section title | 16/24 | 650 | `subtitle1` | The heading of a card, a Job or the detail panel |
| Strong text | 14/20 | 650 | `subtitle2`, `button` | Buttons, tabs, the value of a metric, a heading inside a section |
| Text | 14/20 | 400 | `body1`, `body2` | Everything else: rows, table cells, field values, messages |
| Label | 12/16 | 650 | `overline` | Table headings, the name of a fact or metric, **Technical details** |
| Caption | 12/16 | 400 | `caption` | Help under a field, the description of a card, the second line of a result, chips, tooltips, the label in the frame of a field |

- Paths, hashes and logs use the monospace family in the size of their role.
- Secondary text differs by colour, not by a size between two roles.
- Facts about one thing in one line are separated by commas ([`joinFacts`](../../frontend/src/tools/tools.ts)), and a
  remark on a name stands in parentheses (`withRemark`). The middle dot (U+00B7) is used nowhere.
- Text is not set in capitals, and only the product name in the sidebar has wider letter spacing.
- On a touch screen, the text of a field is 16 px, because iOS zooms the page into a smaller one.

## Spacing

Gaps are 4, 8, 12, 16, 24 or 32 px.

| Place | Gap (px) |
| --- | --- |
| From the edge of the window or the sidebar to the content of a page | 24; 12 when the window is narrower than 900 px |
| Between the title, cards, panes and action row of a page | 16 |
| Between the fields of a form and the sections of a card, detail panel or dialog | 16 |
| Inside a card, detail panel or section | 16; 12 above and below its heading |
| Inside a dialog | 24 at the sides, 16 around the title and the actions |
| Between buttons, between the rows of facts and between choices of one list | 8 |
| Between an icon and its text | 8, or 12 for the product mark and the sidebar |
| Between the parts of one control | 4 |

## Shape and size

- Controls and the boxes inside a card have a radius of 8 px; cards, panes and dialogs have 12 px. A chip is round.
- A field and a button are one line high and stand level in a row. A small button is lower and has the
  same text; it is used only in the footer of a card and inside a section.
- An icon beside text is 20 px, and 16 px where the text is a caption.

## Alignment

- The frame of a card, a pane, a field or a filled button starts at the margin of the page or card. Free
  text starts at the same line.
- An action row that starts with a text button moves left by the padding of that button, so its words and
  not its hidden frame stand at the margin. The [action row](../../frontend/src/components/action-row.tsx)
  and the dialog do this, so a single text button stands in an action row as well.
- A checkbox before its label puts its box at the margin; its explanation stands under the label.
- On a Settings page the name of a setting stands left and its checkbox or short choice ends at the right margin.
- A button beside a field has the height of the field and stands level with it, also when the field has help below.
- The names of facts form one column and their values another, on a common baseline.

## Colour

| Colour | Used for |
| --- | --- |
| Primary (blue) | The main action, text buttons, links, the selected tab or choice, focus, progress |
| Text | Names, values, messages |
| Secondary text (grey) | Labels, captions, descriptions, empty states |
| Success (green) | Completed, available, verified |
| Warning (amber) | A result to look at, an operation that erases data |
| Error (red) | Failed, unavailable, damaged; the button that deletes |
| Page | The ground behind cards and panes |
| Paper (white) | Cards, panes, dialogs, fields |
| Subtle ground | The heading and footer of a card, a collapsed section |
| Divider | Every border and line |

The states of files use the same colours by the [Library state matrix](ui.md#file-and-version-display-states).
The dark sidebar is the only surface with colours of its own.

## Elements

| Element | Look |
| --- | --- |
| Main action of a page or dialog | A filled button, one in its action row and first there |
| Other action | A text button; outlined when it is the only kind of action a card or panel offers |
| Deletion | A red text button; filled red only in the dialog that confirms it |
| State of the Job, Location or series a card or page shows | A chip in the tint of its colour; grey for a state that waits for the user or is over. A table cell states it in words |
| Notice | A tinted box with an icon, as wide as the text around it |
| Group of settings or facts | A card with a heading on the subtle ground; collapsed groups show their effective values in the description |
| Page with a title | Title, cards, action row, over the available width |
| Page with panes | Search or filter row, then panes that fill the window and scroll by themselves |
| Dialog with a form or a question | Title, content and actions without lines between them |
| Dialog with a list, log or directory | Lines above and below the content, which scrolls |
| Empty list | Secondary text: centred in a pane, at the margin on a page |

The file browser is a [separate component](../../frontend/README.md#shared-file-browser). It takes its
font, sizes, colours and radius from the theme, and owns its icons and the height, columns and selection
pattern of its rows.

## Checks

`pnpm styles:check` rejects the usual ways of stating a text size, weight, colour or gap outside the
scales, and a test compares the text table above with the theme. Neither sees alignment: look at the changed
pages in a wide and a narrow window and in both languages, including their loading, empty, error and
disabled states.
