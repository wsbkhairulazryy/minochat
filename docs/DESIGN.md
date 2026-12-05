# MinoChat design system

A warm, quiet, editorial look: cream page, white cards with hairline borders,
light-weight headings, and colour used only for deliberate moments.

- Tokens and component classes: `web/styles/input.css`
- Live preview of every component: http://localhost:8080/styleguide (development only)

## Colour

| Token | Value | Use |
|---|---|---|
| `warm-parchment` | `#f2f0eb` | Page background. Never use pure white for a whole page. |
| `paper-white` | `#ffffff` | Cards and panels that sit on the page. |
| `soft-mist` | `#e3e3e2` | Borders and dividers. |
| `ink-charcoal` | `#292827` | Main text. Never pure black. |
| `stone-gray` | `#666666` | Secondary text and hints. |
| `midnight-wine` | `#421d24` | **The only filled button colour.** |
| `lilac-mist` | `#d4c7ff` | Secondary buttons, selected items, badges. |
| `royal-violet` | `#714cb6` | Links and focus rings only. Never a button or a background. |
| `deep-lagoon` | `#0c4243` | Full-width dark bands only. Never a card or sidebar. |
| `success` / `danger` | `#2f6b4f` / `#a3312b` | System state only (service down, SLA breached, form errors), always next to a word. |

## Type

Inter Variable (self-hosted in `web/static/fonts`). Headings and body use the
light **460** weight (`font-book`, the default); use `font-emphasis` (540) for
emphasis and labels. Don't use bold for headings.

| Class | Size | Use |
|---|---|---|
| `text-display` | 64px | Rare: empty states, the login screen |
| `text-heading-lg` | 49px | Page titles on spacious pages |
| `text-heading-sm` | 28px | Page titles in the app |
| `text-subheading` | 26px | Section titles |
| `text-label` | 19px | Product name, card titles |
| `text-body` | 16px | Default text |
| `text-body-sm` | 14px | Table rows, secondary text, buttons |
| `text-caption` | 12px | Timestamps, metadata |

Use `tabular-nums` for numbers that line up (times, counts, ticket numbers).

## Spacing and shape

- 4px grid: Tailwind's default scale (`p-1` = 4px, `p-4` = 16px).
- Content max width 1200px, side padding 24px (`px-6`).
- Radius 8px (`rounded-lg`) for inputs, tabs and small buttons; 16px (`rounded-2xl`) for cards and large buttons.
- **No drop shadows.** Cards are separated by the white-on-cream contrast and a 1px border.
- The only shadow, `shadow-subtle`, is a 1px violet inner ring for focus or selection.

## Components

| Class | What it is |
|---|---|
| `btn btn-primary` | Main action on a screen. Use one per view. |
| `btn btn-secondary` | Secondary action (lilac with a dark outline). |
| `btn btn-ghost` | Low-emphasis action: Cancel, toolbar items. |
| `btn-lg` | Add to any button for a 48px, 16px-radius version. |
| `card` | White panel on the page. |
| `label`, `input`, `hint`, `error` | Form fields. Set `aria-invalid="true"` on an input with an error, and link the message with `aria-describedby`. |
| `badge` | Lilac pill for tags and counts. |
| `status status-ok` / `status status-down` | Dot plus a word for system state. |
| `status status-neutral` | Dot plus a word for a state that needs no alarm yet (a customer waiting 3 min). |
| `link` | Violet link that underlines on hover. |
| `link back-link` | "← Up one level" link. 44px tap area without taking more room. Use the `BackLink` template. |
| `table-stack` | Add to a `<table>`: on phones each row becomes a small card. Put `data-label="…"` on cells whose meaning isn't obvious without the column heading. |
| `composer` + `composer-mode` | The message box with its Reply / Note switch (radio buttons styled as tabs). In Note mode the box gets a dashed violet border and the button says "Add note". |
| Saved replies picker | A `<details>` above the composer; typing **/** opens it. Items are buttons with `data-insert`; `app.js` puts the text in the box. |
| Agent notes | Right-aligned, white with a dashed violet border and "Note for your team · the customer can't see this". Automatic notes stay centred. |
| `htmx-request-show` / `htmx-request-hide` | Swap a button's label while its request runs ("Summarise" → "Summarising…"). |
| `SettingsTabs` (template) | Underlined tabs across the settings pages. One page per tab; no "← Company settings" links. |

## Navigation

- From 1280px (`xl`) the header shows every section in a row. Below that it
  shows Inbox (with its count) and a **Menu** button that opens the rest.
- Order: daily work first (Inbox, Tickets, Contacts, Knowledge, Saved
  replies), then Users and Settings. Audit log and System status live in the
  account menu. The bell (notifications) sits next to the account menu.
- On phones the Menu button and bell are icons only (with screen-reader
  labels), so the header fits 375px.
- Header menus are `<details>`; `app.js` closes them on Escape or a click outside.
- The avatar carries a small dot: green (`success`) when the person is
  Available for chats, grey when Away. The account menu switches it, with
  the word next to it.

## Charts (reports)

- Drawn as server-side SVG; no chart library and no inline script.
- Two series only so far: `chart-1` `#9a3f52` (website chat) and `chart-2`
  `#0d9488` (WhatsApp), checked with the colour-blind validator. A single
  series uses `chart-1`. Don't use the brand violet or status colours for data.
- Columns at most ~24px wide with 4px rounded ends at the top, square at the
  baseline, and a 2px gap between stacked segments. Hairline, solid gridlines.
- A legend for two or more series; each mark has a `<title>` and an
  `aria-label`; a "Show as a table" view or the values beside the bars.
- Phones get their own narrower layout so axis text stays readable.

## Rules

- Left-align headings and paragraphs; don't centre text longer than two lines.
- Don't add new accent colours (blue, green, red) for decoration.
- The page header is sticky, semi-transparent and blurred, with a 1px bottom border.
  It is always full width, so the logo and menu stay in the same place on
  every page; page content below is centred (max 1200px), except the inbox,
  which uses the full width for its columns.
- Inline `<script>` and `onclick=` are blocked by the security policy. Use HTMX attributes, or a file in `web/static/js`.
- Every tap target is at least 44px tall on phones (buttons, tabs, menu items,
  checkbox rows). Make the whole label clickable for checkboxes and radios.
- No page may scroll sideways at 375px. Give grids `grid-cols-1` (not an implicit
  auto column) so long text truncates instead of widening the page.
- Red means "act now": a customer waiting 15 minutes or more (`LongWait`),
  a failed delivery, a form error. Shorter waits use `status-neutral`.
- One filled (wine) button per view. In a conversation that is **Send**;
  Close and Assign are outlined.
- Scrolling areas (the message thread, code blocks) get `tabindex="0"` and a
  label so keyboard users can scroll them, and a solid background (a
  see-through background on a scrolling area can leave smears while scrolling).
- A live-refreshing wrapper (`hx-get` + `hx-select`/`hx-target`) that contains
  forms or links needs `hx-disinherit="*"`, or the forms inherit its swap and
  only part of the page changes after saving.
- Popovers open where they cover nothing the person is using: the saved
  replies list opens above the whole composer; dropdown menus that start at
  the left edge on phones open to the right (`left-0 sm:right-0`).
- Rows of tabs never wrap: on phones they scroll sideways (`tabs-scroll`,
  `data-scroll-current`), fade at the edges that have more, and keep the
  current tab in view.
- Show who or what a message is about: notifications and lists name the
  customer ("Visitor 7a65" when they gave no name), never "a conversation".
- Labels: customer labels are outlined (`border-soft-mist bg-paper-white`),
  conversation labels are lilac (`bg-lilac-mist`), both small rounded text,
  never coloured by meaning. The inbox list shows up to three.
- Choices a customer can tap (chat menus) are lilac secondary buttons under
  the latest message, at least 44px tall, wrapping onto new lines.
- Process stages are pills joined by arrows: the current one wine-filled
  with `aria-current="step"`, done ones outlined with ✓, later ones dashed.
  Checklist items are full-width rows with `role="checkbox"` buttons.
- Server-redrawn editors start with a hidden default Save button, so Enter
  in a text box saves instead of pressing the first button (often Remove).
- Editors that build a list of lines (automation rules) redraw the form on
  the server when a dropdown changes; each line is a bordered box with its
  Remove button on the right (below on phones), and every select has a
  screen-reader label naming the line ("Condition 2: value").
- Build new screens from these classes. Add a new component here and to the style guide before using it in several places.
