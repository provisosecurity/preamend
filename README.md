![preamend: see what breaks before you upgrade a Helm chart](./art/banner.png)

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-d4642a?style=flat-square" alt="License: Apache 2.0"></a>
  <img src="https://img.shields.io/badge/Terraform-helm__release-844FBA?style=flat-square&logo=terraform&logoColor=white" alt="Terraform helm_release">
  <img src="https://img.shields.io/badge/status-early-d29922?style=flat-square" alt="Status: early">
</p>

**preamend** upgrades the Helm charts in your Terraform, and tells you what
breaks before you merge.

Say you set `controller.opentelemetry.enabled = true` on `ingress-nginx` 4.9.1,
and a bot opens a pull request for 4.15.1. CI is green, so you merge. **That
setting no longer exists.** Helm ignores it and stops adding the OpenTelemetry
container, with no error and no warning. preamend tells you first.

![preamend lists three outdated charts. One ingress-nginx setting stops working, and it goes to stage first](./art/terminal.svg)

## What it catches

- **Dead settings**: values you pass that the new chart no longer uses
- **CRDs Helm leaves behind**: which ones changed, and the command to apply them
- **Breaking changes**: quoted from the release notes of the chart and the app
- **Changed defaults**: every default that was removed or changed
- **Risky jumps**: 0.x charts, and small chart updates that bring a much newer app

[See a full report](./art/report.png).

## Install

On a Mac or Linux:

```bash
curl -fsSL "https://github.com/provisosecurity/preamend/releases/latest/download/preamend_$(uname -s)_$(uname -m).tar.gz" | tar xz preamend
sudo mv preamend /usr/local/bin/
```

With Go 1.27 or newer: `go install github.com/provisosecurity/preamend/cmd/preamend@latest`.
Windows builds are on the [releases page](https://github.com/provisosecurity/preamend/releases).

## Use

```bash
preamend --dir infra                        # what's outdated, and what to look at
preamend --dir infra --show ingress-nginx   # one full report
preamend --dir infra --open-prs             # open a pull request for each upgrade
```

Only `--open-prs` changes anything. It needs `git` and a logged-in
[`gh`](https://cli.github.com), or [`glab`](https://gitlab.com/gitlab-org/cli) for
GitLab. To try preamend without your own Terraform,
clone this repository and use `--dir examples/shop`.

**Stage first, then prod:**

```bash
preamend --first stage --soak 72h --open-prs
```

This upgrades stage. Run it again after 72 hours, for example from a daily job,
and it upgrades the rest to the version stage ran.

**More:** `--jump major` allows major versions, `--details` shows what was
skipped and why, and `--ai` adds a risk rating from Claude. All options and
everything preamend can read are in the [reference](docs/reference.md).

## Use it with Renovate

Renovate opens the pull request, and preamend comments on it with what breaks.
It works for pull requests from anyone, not only from Renovate. Add
`.github/workflows/preamend.yml`:

```yaml
on:
  pull_request:
    paths: ["**.tf", "**.tfvars", "**.tfvars.json"]
permissions:
  contents: read
  pull-requests: write
jobs:
  preamend:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: provisosecurity/preamend@d5cd295715a94c2bc58bb94939276f27110373b1 # v0.3.0
```

The long number is the exact commit, which can't be changed later the way a tag
can. The action builds preamend from the code at that commit.

On your own machine, `preamend --against main` checks the current branch.

## Is it safe to run?

Don't take our word for it. Each of these can be checked:

- **It only reads your files.** It writes to its own download cache and a
  temporary folder. Only `--open-prs` changes your repository.
- **It needs no cloud or cluster access**, and never runs Terraform or Helm. The
  only programs it starts are `git`, `gh` or `glab`, and Docker's login helper if a private
  registry needs it.
- **It uses your registry login only when a registry asks for one**, and sends it
  only to that registry and the login server it names. [How that works](docs/reference.md#private-registries).
- **It tracks nothing.** It connects to your chart repositories and to GitHub for
  release notes. Claude is contacted only with `--ai`.
- **Releases are scanned** since v0.2.1, for known vulnerabilities and leaked
  secrets, and not published if one is found. [See the scans](https://github.com/provisosecurity/preamend/actions/workflows/scan.yml).
- **Downloads are signed** since v0.2.1, by the GitHub workflow that built them
  from this code. To check one:

  ```bash
  gh attestation verify preamend_Linux_x86_64.tar.gz --repo provisosecurity/preamend
  ```

To try it without installing anything, run it in a container that can't change
your files:

```bash
docker run --rm -v "$PWD:/code:ro" -w /code golang:1.27-alpine \
  go run github.com/provisosecurity/preamend/cmd/preamend@latest
```

Questions: [hello@provisosecurity.com](mailto:hello@provisosecurity.com).

## How well it works

On 95 public Terraform repositories: no crashes, 295 of 295 test upgrades
changed exactly one line, and 9 of 9 settings reported dead really were. It
stays quiet when it isn't sure, so it [can miss some](docs/reference.md#which-settings-are-checked).

Reports say when something couldn't be checked.

## Roadmap

**Next**, to check more of what people already have:

- Settings in `dynamic "set"` blocks
- `for_each` maps built with functions such as `merge`
- Trying private registries and GitLab on real servers

**If people ask for it:**

- Comments on GitLab merge requests, as on GitHub
- Charts installed by Argo CD or Flux instead of Terraform

**Not planned:** running Terraform or Helm, or needing access to your cluster.

Want something sooner, or something else?
[Open an issue](https://github.com/provisosecurity/preamend/issues).

## Contributing

The most useful contribution is a piece of Terraform that preamend reads wrong.
See [CONTRIBUTING.md](CONTRIBUTING.md), and [SECURITY.md](SECURITY.md) for
security problems. Licensed under [Apache 2.0](LICENSE).

---

<p align="center">
  <a href="https://provisosecurity.com">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="./art/proviso-dark.svg">
      <img alt="Proviso" src="./art/proviso-light.svg" height="40">
    </picture>
  </a>
</p>

<p align="center">
  Built and maintained by <a href="https://provisosecurity.com">Proviso Security</a>.<br>
  preamend proposes upgrades. Proviso limits what your AI agents may change. Each works without the other.
</p>
