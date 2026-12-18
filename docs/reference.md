# Reference

## Options

| Option | Default | What it does |
|---|---|---|
| `--dir` | `.` | Folder of Terraform files to scan. `preamend infra` works too |
| `--jump` | `minor` | Largest upgrade to look for: `patch`, `minor` or `major` (one major at a time) |
| `--show CHART` | | Print one chart's pull request text (`all` for every chart) |
| `--details` | off | Files, full addresses, and why a chart was skipped |
| `--against REF` | | Check the chart versions changed since this branch or commit, instead of looking for new ones. With `--show all`, prints one Markdown comment |
| `--first PARTS` | | Stacks to upgrade first, by a part of their path, e.g. `stage` |
| `--soak` | `72h` | How long the first stacks run a version before the rest get it |
| `--ai` | off | Add Claude's risk assessment |
| `--open-prs` | off | Open one pull request per upgrade |
| `--base` | `main` | Branch the pull requests start from |
| `--remote` | `origin` | Remote to push branches to |

## Pull requests

`--open-prs` needs `git`, a logged-in `gh` or `glab`, and no uncommitted changes. Each
pull request changes only the version line and carries the full report. A branch
that was already pushed isn't opened again. Branches start with `preamend/`.

## Checking someone else's pull request

The GitHub Action keeps one comment on the pull request up to date, and also
puts the report in the run's summary. Its inputs are `dir` (default `.`) and
`token` (default: the job's own token). It expects the `pull_request` event and
a plain `actions/checkout`.

Pull requests from forks get a token that can't comment, so their report is only
in the summary. Don't switch to `pull_request_target` to work around that.

Charts that a pull request adds or removes aren't checked, and neither is a
release that moves to a different chart.

## Where the version comes from

| In your Terraform | What changes |
|---|---|
| `version = "1.2.3"` in the `helm_release` | That line |
| `version = var.x`, and a module call passes `x` | The module call, so each stack gets its own pull request |
| `version = var.x`, and nothing passes it | The variable's default |
| `try(var.x.version, "1.2.3")` | The fallback, unless something in the codebase sets `x` |
| `version = var.argocd.version`, or `local.x` | The value inside the object, wherever it's written |
| A `.tfvars` file sets it | That file's line, so each environment gets its own pull request |
| `for_each = local.charts` and `version = each.value.version` | The version in that item of the map, one pull request for each chart |
| A wrapper module with `chart`, `repository` and `chart_version` | `chart_version`, never the module's own `version` |

A `.tfvars` file belongs to its own folder, or to the nearest folder above it with
Terraform code. If some environments set a version there and others use the
variable's default, only the files are upgraded. `.tfvars.json` files work
the same way.

The map for `for_each` can be a local, a variable, or written in place, and can be
filtered with `if`. It can also be made from a list, as in
`{ for c in local.charts : c.name => c }`, or merged from such maps with `merge`,
where a later map's key replaces an earlier one. A map built any other way, or a
`merge` with an argument it can't read, is shown as not checked.

The chart and repository can come from a variable or a local too. A shared
module is upgraded in every stack that uses it, and the pull request lists
them. A module nothing in the folder uses is shown as `unknown`: check who uses
it before you merge.

Known wrapper modules include `aws-ia/eks-blueprints-addon` and
`cloudposse/helm-release`. A module from elsewhere that picks its own chart
version inside isn't visible to preamend.

Charts can come from HTTP repositories and OCI registries.

## GitLab

`--open-prs` opens merge requests with [`glab`](https://gitlab.com/gitlab-org/cli)
when the remote is on GitLab. If your server's name doesn't contain `gitlab`, set
`GITLAB_HOST` to it.

To check merge requests, add this job. It needs no token. The report is in the job's
log, and the merge request links to it. It doesn't post a comment.

```yaml
preamend:
  image: golang:1.27
  rules:
    - if: $CI_PIPELINE_SOURCE == "merge_request_event"
      changes: ["**/*.tf", "**/*.tfvars", "**/*.tfvars.json"]
  variables:
    GIT_DEPTH: 0
  script:
    - go run github.com/provisosecurity/preamend/cmd/preamend@latest --against "$CI_MERGE_REQUEST_DIFF_BASE_SHA" --show all > preamend.md
    - cat preamend.md
  artifacts:
    expose_as: preamend report
    paths: [preamend.md]
```

## Private registries

Log in the way you do for Helm. preamend uses the same logins:

```bash
helm registry login registry.example.com           # oci:// registries
helm repo add NAME URL --username USER --password-stdin   # HTTP repositories
```

`docker login` works for `oci://` registries too, with its keychain and cloud
helpers. With the GitHub Action, log in with a step before it.

It always tries without a login first. If the server refuses, it sends the login
you saved for that server, and no other. For a registry that uses tokens, the
login goes to the token address the registry names, as Helm and Docker do. Logins
written in Terraform (`repository_password`) aren't read.

## Which settings are checked

Values in `set`, `set_sensitive` and `values = [...]`. In `values`, preamend
reads:

- YAML text, with or without `${...}` in it
- `yamlencode({...})`, including `merge(...)`
- `file(...)` and `templatefile(...)` inside the scanned folder
- any of these behind a `local`, a condition, `concat` or `compact`
- any of these behind a variable: what each module call passes, the variable's
  default, or what `.tfvars` files set

In a `dynamic "set"` or `dynamic "set_sensitive"` block, preamend reads the
names when its `for_each` is a map or list it can find as above, and the
`name` is the key, an attribute of the item, or text around them, such as
`"ingress.${set.key}"`. A custom `iterator` works too, and so does a `for_each`
built with `merge(...)`. If any name can't be worked out, for example because a
`merge` argument is set by whoever uses the module, the block is listed as not
read.

When an upgrade changes only some stacks, only those stacks' settings are
checked. A variable nothing in the folder sets is listed as not read.

It needs only the names of your settings, and never prints what you set them to.

**A setting is reported when** the old chart used it and the new one has it
neither in its defaults nor in its templates. Subcharts are checked the same
way. When a template hands a whole group of settings on, preamend can't tell
which ones are used, so it stays quiet. That means few false alarms, but it can
miss some.

A setting you only turned off (`false`) is listed separately. Losing it usually
changes nothing, but what it turned off may now always be on.

What it can't read is listed under "Not checked" in the report, and the table
says "partly checked".

## Downloads

Charts are kept in your user cache folder (`~/Library/Caches/preamend` on a Mac,
`~/.cache/preamend` on Linux), so each chart version is downloaded once. That includes charts from private
registries.
Repository indexes are downloaded again only when they changed, if the server
supports that. Files unused for 30 days are removed. It's safe to delete the
folder.

## CRDs

Helm installs the CRDs in a chart's `crds/` folder on the first install and
never updates them. preamend compares them between the two versions, ignoring
help texts, and lists what's new or changed. CRDs that a chart keeps in its
templates aren't listed: Helm updates those itself.

It can't tell whether something else already manages the CRDs. If so, skip that
part of the report. CRDs of a subchart that's turned off aren't listed, but
`helm show crds` prints them too.

## Release notes

preamend reads the notes in the chart repository, and the GitHub releases of the
projects the chart names. It quotes lines about breaking changes as they are, so
read the full notes too.

GitHub allows 60 requests an hour without a token. For more:

```bash
GITHUB_TOKEN=$(gh auth token) preamend --dir infra
```

The token is only sent to `api.github.com`.

## How stage-first works

This applies to a shared module whose stacks all take the variable's default.

1. **First pull request.** Adds `chart_version = "NEW" # preamend: stage-first`
   to the module call of each stack whose path contains `stage`.
2. **Waiting.** Later runs show how long stage has had the version, counted
   from that line's commit on the base branch.
3. **Second pull request.** Raises the default to the version stage ran and
   removes the marked lines. Stage's plan doesn't change.

preamend only removes lines that carry its marker.

## `--ai`

Sends the findings, the names of the values you set (not their contents) and
the release notes to Claude. Sign in with `ant auth login` or set
`ANTHROPIC_API_KEY`. It makes one request per upgrade.
