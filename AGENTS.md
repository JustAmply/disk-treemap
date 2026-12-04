# disk-treemap

- On Windows, run `./scripts/check.ps1` before handoff.
- Build the image after changes to `Dockerfile`, `docker-compose*.yaml`, or `web/`. `docker compose config` checks Compose configuration only.
- Normalize filesystem paths from new HTTP inputs with `pathutil.NormalizeWithinRoot` before store or filesystem access. Test every new path-accepting endpoint with a path outside `ANALYZE_ROOT` and assert rejection.
