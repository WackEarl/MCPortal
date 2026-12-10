# MCPortal brand assets

Chosen design: a portal gate in front of the wordmark "MCPortal". "MCP" and the gate are highlighted in violet; "ortal" is styled like "appr" in the [approk](https://github.com/WackEarl/approk) logo, so the two projects look related.

| File | Use |
| --- | --- |
| `logo.svg` / `logo-dark.svg` | Wordmark for light / dark backgrounds (README header) |
| `banner.svg` / `banner-dark.svg` | 1280×320 banner with the tagline "One MCP endpoint. Human-approved unlocks." (transparent) |
| `icon.svg` | Square portal-gate icon (favicon source, transparent) |
| `favicon-16.png` … `favicon-512.png` | Raster icon sizes 16, 32, 48, 180 (Apple touch), 192, 512 (transparent) |
| `social-preview.svg` / `social-preview.png` | 1280×640 GitHub social preview image (light background) |

## Colours

| Element | Light | Dark |
| --- | --- | --- |
| Portal gate and "MCP" | `#8250df` | `#a371f7` |
| "ortal" | `#565658` | `#e6e6e6` |
| Tagline | `#57606a` | `#b1b7bf` |
| Icon | `#8957e5` | `#8957e5` |

Contrast against the GitHub backgrounds `#ffffff` (light) and `#0d1117` (dark):

- Violet `#8250df` on `#ffffff`: 5.05:1; `#a371f7` on `#0d1117`: 5.64:1 (WCAG AA for text).
- Grey `#565658` on `#ffffff`: 7.32:1; `#e6e6e6` on `#0d1117`: 15.16:1.
- Tagline `#57606a` on `#ffffff`: 6.39:1; `#b1b7bf` on `#0d1117`: 9.37:1.
- Icon `#8957e5`: 4.61:1 on `#ffffff`, 4.11:1 on `#0d1117` (above 3:1 for graphical objects).

## Fonts and licences

All text in these files is converted to vector paths; no font files are embedded or distributed.

- **Poppins SemiBold** for "MCP": Copyright 2020 The Poppins Project Authors (https://github.com/itfoundry/Poppins), [SIL Open Font License 1.1](https://openfontlicense.org).
- **Inter Medium** for the tagline: Copyright 2016 The Inter Project Authors (https://github.com/rsms/inter), [SIL Open Font License 1.1](https://openfontlicense.org).
- "ortal" is a custom geometric lettering derived from the approk "appr" letterforms.

The logo assets themselves are covered by the repository's [MIT license](../LICENSE).
