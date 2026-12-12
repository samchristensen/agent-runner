# Forgejo (`sam-forgejo`)

Self-hosted Forgejo for projects: one **organization per project**, every repo
private. Web UI: https://sam-forgejo.exe.xyz (exe.dev login). From VMs:
https://forge.int.exe.xyz (the `forge` peer integration, attached to `auto:all`).

## Identity: nobody holds a Forgejo credential

```
browser / VM ──exe.dev proxy──▶ forge-auth :8000 ──▶ Forgejo 127.0.0.1:3000
                (sets X-ExeDev-Email or X-Exedev-Source-Vm, strips forgeries)
```

`forge-auth` (`cmd/forge-auth`) maps exe.dev's identity headers to a Forgejo user:

| Caller | Forgejo user |
|---|---|
| you (exe.dev login, or an exe.dev VM token) | `sam` (site admin) |
| a VM through `forge.int.exe.xyz` | a user named after the VM, created on first use with **no access** |
| anyone else | 401 / 403 |

Web pages and git over HTTP use Forgejo's reverse-proxy auth (`X-WEBAUTH-USER`).
The API doesn't accept that, so for `/api/` the shim adds its own admin token
(`/etc/forge-auth/token`, root-only, only on this VM) plus `Sudo: <user>`: the call
runs with exactly that user's rights. Client `Authorization`, `Sudo` and
`X-WEBAUTH-*` headers are always dropped. Cross-site browser API writes get 403.

So access is per VM: the hub grants a worker VM write on one repo for one task
and takes it back afterwards. Workers can push branches and open PRs; branch
protection on `main` lets only `sam-agent-hub` push or merge.

Gotcha: Forgejo silently drops allow-list users who don't have write access
yet. Grant access first, then set branch protection.

## Files

- `app.ini` → `/etc/forgejo/app.ini` (secrets generated with `forgejo generate secret`)
- `forgejo.service`, `forge-auth.service` → `/etc/systemd/system/`
- Data: `/var/lib/forgejo` (SQLite + repos). Back it up.

Users `forge-auth` (the shim's admin token) and `sam` were made with
`forgejo admin user create`.
