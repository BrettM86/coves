# Production architecture diagram

`coves-architecture.png` shows the production deployment: the one prod server and its Compose stacks (Coves, Tidepool, aggregators), Caddy routing, Cloudflare, and the outside services each part talks to. Thick arrows are the main request path.

- `coves-architecture.drawio` is the editable source. Open it at <https://app.diagrams.net> or in the draw.io desktop app.
- `build.py` generates the `.drawio` and `.svg` from one layout spec: `python3 build.py . --public`. Render the PNG from the SVG with any headless browser at 2x.

The diagram is a snapshot (see the date in its corner). Update it when a service, host, or external dependency is added or removed.
