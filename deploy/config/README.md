# Configuration Examples

`codeq.example.yml` is the canonical file-based configuration example for the
server. It mirrors the environment variables documented in
`docs/14-configuration.md`.

Use it as a starting point for non-containerized deployments:

```bash
cp deploy/config/codeq.example.yml ./codeq.yml
```

For Docker Compose and Helm deployments, prefer the templates under
`deploy/docker-compose` and `helm/codeq`; those paths inject configuration
through environment variables or chart values.

## Settings that widen access

Nothing that widens access is on by default. Each of these is off unless the
file or the environment sets it, and the server logs a warning at startup
while one is on.

| Setting | Environment | What it does when `true` |
|---|---|---|
| `devAllowRoleHeader` | `DEV_ALLOW_ROLE_HEADER` | A request whose token carries no role takes its role from the `X-Role` request header. Any producer token can then act as an administrator of its own tenant. For local development only. |

`env` does not turn any of them on. A setup that sends the `X-Role` header,
as `codeq --admin` does, has to set `devAllowRoleHeader: true`, or use a token
that carries the `ADMIN` role or the `codeq:admin` scope.

