# MCPicnic — Brand Kit (Exchange Jack)

Complete vector, raster, favicon, desktop app icon, social banner, and design-token package for **MCPicnic**, the short name for **Model Context Picnic**, an open-source hub that connects tools to assistants with scoped permissions.

Open [`preview.html`](./preview.html) in any browser to compare light and dark marks, inspect the icon at 16–96 px and copy palette colors.

Miambi Consulting LLC owns the MCPicnic brand. It operates as [Miambi](https://miambi.ai/) and supports open-source developers. See the [brand usage guidelines](../TRADEMARKS.md).

---

## Core Identity

- **Concept:** Two parallel machined telephone-exchange jack sleeves — an open circular bore above paired with a concave cradle embracing a solid vermilion patch plug below. The mark visualizes scoped authorization: one port stays open, one is explicitly patched.
- **Minimum size:** `16 × 16 px` (clearspace = `25%` of mark width on all sides, i.e., `12` units around the `48 × 48` viewBox).
- **Wordmark:** `MCPicnic` in **IBM Plex Mono** (medium weight, mixed-case spelling, approximately `0.023em` tracking). All SVG lockups in `svg/lockup/` use pure vector paths and require no installed fonts.

---

## Color Palette

| Token | Hex | Role | Light Contrast | Dark Contrast |
| --- | --- | --- | --- | --- |
| **Charcoal** (`--mp-charcoal`) | `#1E1D1B` | Primary ink, light-mode mark/wordmark, dark canvas | `14.3:1` on Parchment | — |
| **Parchment** (`--mp-parchment`) | `#F2ECE0` | Primary paper canvas, dark-mode mark/wordmark | — | `14.3:1` on Charcoal |
| **Vermilion** (`--mp-vermilion`) | `#D94126` | Active patch plug, scoped-access signal, accent | `3.8:1` on Parchment | `3.8:1` on Charcoal |
| **Warm Slate** (`--mp-fg-muted`) | `#5C5852` | Secondary copy on light surfaces | `6.0:1` on Parchment | — |
| **Warm Stone** (`--mp-fg-muted` dark) | `#A9A295` | Secondary copy on dark surfaces | — | `6.6:1` on Charcoal |

---

## Directory Map

| Folder | Contents |
| --- | --- |
| `svg/mark/` | Standalone `48×48` marks (light, dark, `currentColor` mono, solid mono) + `512×512` full-bleed tiles & rounded squircles |
| `svg/lockup/` | Pure-path (font-free) horizontal lockups, stacked lockups, and standalone `MCPicnic` wordmarks |
| `svg/social/` | `1200×630` Open Graph cards, `1280×640` GitHub social previews, and `960×200` README headers (light & dark), plus the `1600×400` Google Forms header |
| `raster/favicon/` | Adaptive `favicon.svg` (auto light/dark), multi-res `favicon.ico` (16/32/48), PNG favicons, `apple-touch-icon.png`, Android Chrome icons, `mstile-150x150.png`, `site.webmanifest` |
| `raster/marks/` | Transparent PNG marks in light & dark (`16`, `32`, `64`, `128`, `256`, `512`, `1024` px) |
| `raster/avatars/` | Full-bleed square avatars (`512`, `1024` px, light & dark) for GitHub, X, Discord, npm, PyPI |
| `raster/app-icon/` | macOS `MCPicnic.icns` + `1024×1024` light & dark squircle PNGs for Electron/Tauri/desktop |
| `raster/lockups/` | `@2x` and `@4x` transparent PNG horizontal & stacked lockups |
| `raster/social/` | Rendered PNGs for OG (`1200×630`), GitHub social (`1280×640`), and `@2x` README headers (`1920×400`) |
| `tokens/` | `brand-tokens.json`, `brand-tokens.css`, `tailwind-preset.js`, and typed `MCPicnicMark.tsx` React component |

---

## Copy-Paste Snippets

### HTML `<head>` Favicons & Webmanifest

Copy the contents of `raster/favicon/` to your website’s public root, including the Android icons referenced by the manifest.

```html
<link rel="icon" href="/favicon.svg" type="image/svg+xml" />
<link rel="icon" href="/favicon.ico" sizes="48x48" />
<link rel="icon" href="/favicon-32x32.png" type="image/png" sizes="32x32" />
<link rel="icon" href="/favicon-16x16.png" type="image/png" sizes="16x16" />
<link rel="apple-touch-icon" href="/apple-touch-icon.png" />
<link rel="manifest" href="/site.webmanifest" />
<meta name="theme-color" content="#F2ECE0" media="(prefers-color-scheme: light)" />
<meta name="theme-color" content="#1E1D1B" media="(prefers-color-scheme: dark)" />
```

### Adaptive GitHub README Header

Use these relative paths in the repository-root README.

```html
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="./brand-kit/svg/social/mcpicnic-readme-header-dark.svg" />
  <source media="(prefers-color-scheme: light)" srcset="./brand-kit/svg/social/mcpicnic-readme-header-light.svg" />
  <img alt="MCPicnic — Model Context Picnic" src="./brand-kit/svg/social/mcpicnic-readme-header-light.svg" width="100%" />
</picture>
```

### React / TSX Inline Mark

The [React component](./tokens/MCPicnicMark.tsx) has a named export. Adjust the import path relative to your component.

```tsx
import { MCPicnicMark } from "./brand-kit/tokens/MCPicnicMark";

export function ProjectIcon() {
  return <MCPicnicMark size={24} variant="light" aria-label="MCPicnic" />;
}
```

---

## Usage Rules

- **Do** invert Charcoal (`#1E1D1B`) to Parchment (`#F2ECE0`) on dark backgrounds while keeping Vermilion (`#D94126`) constant.
- **Do** use `mcpicnic-mark-mono.svg` (`currentColor`) for monochrome badges, CLI output, or single-ink print.
- **Don't** apply drop shadows, gradients, glows, outlines, or stretch the `48×48` aspect ratio.
- **Don't** rotate the mark or recolor the vermilion plug on standard light/dark lockups.
