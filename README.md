# git-server

[Tokens](#tokens) · [Coolify Deployment](#coolify-deployment) · [Use from a machine](#use-from-a-machine) ·
[Operations](#operations) · [Development](#development)

A minimal private git server over HTTPS, with no web UI. Each machine authenticates with its own token. Native `git http-backend` handles all git traffic.

## Tokens

Create one token per machine:

```sh
t=$(openssl rand -hex 32); echo "token: $t"; printf %s "$t" | sha256sum | cut -d' ' -f1
```

- Keep the token only on that machine. You enter it as the password on the first push.
- Add `<machine>:<hash>` to `AUTH_TOKENS`, for example `laptop:3f9a…`. On macOS, use `shasum -a 256` instead of `sha256sum`.
- To revoke a machine, remove its entry and restart the app.

## Coolify Deployment

| Setting            | Value                                                           |
| ------------------ | --------------------------------------------------------------- |
| Build pack         | `Railpack`                                                      |
| Output type        | `Web application`                                               |
| Port               | `8080`                                                          |
| Base directory     | `/`                                                             |
| Domains            | `https://git.example.com`, with a DNS A/AAAA record to the VPS  |
| Persistent Storage | Volume mount at `/repos`                                        |
| Gzip compression   | `Disabled` (Advanced → Proxy); packfiles are already compressed |

| Variable      | Required | Purpose                                                                         |
| ------------- | -------- | ------------------------------------------------------------------------------- |
| `AUTH_TOKENS` | Yes      | `name:<sha256 hex>` entries, one per machine, separated by commas or whitespace |
| `REPO_ROOT`   | No       | Repository directory, default `/repos`                                          |

## Use from a machine

```sh
git config --global credential.helper osxkeychain   # Windows: manager · Linux: libsecret, or store (plaintext)
git remote add private https://git.example.com/myproject.git
git push -u private main    # creates the repo; username: anything, password: the token
git clone https://git.example.com/myproject.git
```

- Repo names use letters, digits, `.`, `_` and `-`, with no subfolders. The `.git` suffix is optional.
- The first push of a new name creates the repo on the server, with `main` as its default branch.

## Operations

- **Long pushes fail after 60 s:** Coolify's Traefik stops reading a request body after 60 s by default. In Coolify → Servers → Proxy, add `--entrypoints.https.transport.respondingTimeouts.readTimeout=600s` to the Traefik command and restart the proxy.
- **List or delete repos:** in the app's Coolify terminal, run `ls /repos` or `rm -rf /repos/<name>.git`.
- **Recover from a bad force-push:** the server keeps a reflog for about 30 days, recording which machine pushed what. View it with `git -C /repos/<name>.git log -g --format='%h %gn %gd %s' main`, then push the lost commit back.
- **Purge rewritten history** (e.g. a leaked secret) right away:

  ```sh
  git -C /repos/<name>.git reflog expire --expire-unreachable=now --all
  git -C /repos/<name>.git gc --prune=now
  ```

## Development

Requires Go and `git` on `PATH`.

```sh
go test ./...    # integration tests: push, clone, chunked push, auth, path validation
AUTH_TOKENS=dev:$(printf %s devtoken | sha256sum | cut -d' ' -f1) REPO_ROOT=$(mktemp -d) go run .
git clone http://x:devtoken@localhost:8080/demo.git   # after pushing demo to it
```
