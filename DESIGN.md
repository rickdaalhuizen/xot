# Design rules

Tokens live in `:root` of `internal/web/static/style.css`, dark overrides in the `prefers-color-scheme` block. This file holds only what the CSS cannot say.

## Color

- One warm neutral family (hue 85) for ground, surface, edge and text.
- Amber is the mark's bottom-right square and the one primary action per view. The send button is amber only while the form is valid.
- Amber on the light ground has a contrast ratio of 1.84: never use it for text or a border.
- Red only for failures.

## Flat

- No shadows, blur, web font or icon library. Depth is the `surface` tone: inputs, composer, cards and Status rows are filled, not outlined. The `edge` hairline only separates (settings headings, `hr`, table header). One radius, `--r1`. A button inside a `surface` card is filled with `ground`.
- No gradients. The one exception is the fade above the composer.
- The mark's amber square breathes and the busy dots pulse while a run works. Those are the only animations besides user-triggered transitions.

## Type

- System fonts. Monospace for anything the owner would copy or compare: ids, URLs, keys, code, inputs.

## Layout

- One column at every width. Replies sit on the ground. Only the owner's message gets a `surface`.
- Every input, select and button is at least `tap` high. The one exception is Back to latest (2rem).
- Every field has a visible label. The composer is the only exception.
- Navigation shows only what exists.
- Status is key-value rows, no charts. A pending approval is a `surface` card whose Approve button is the primary action.

## CSS

- Hover styles sit inside `@media (hover: hover)`.
- Animation sits inside `@media (prefers-reduced-motion: no-preference)`.
