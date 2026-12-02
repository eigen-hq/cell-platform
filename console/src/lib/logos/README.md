# App logos

Shown in the console next to an app or container of the same Helm chart,
image or name (`src/lib/logos.ts`). A file here wins over the project's mark
from simple-icons (CC0-1.0 drawings; the marks stay their owners'
trademarks), which `logos.ts` imports by name for a curated list. They are the projects' own marks, used to name their
software, and stay under their projects' terms:

| File | Project | Source |
|---|---|---|
| forgejo.svg | Forgejo | codeberg.org/forgejo/governance (CC BY-SA 4.0) |
| nextcloud.svg | Nextcloud | nextcloud.com/brand (trademark of Nextcloud GmbH) |

Changed here: inline `style` attributes became presentation attributes
(`fill`, `stroke`), so the console's CSP (`style-src 'self'`) has nothing to
refuse. The drawing is unchanged.
