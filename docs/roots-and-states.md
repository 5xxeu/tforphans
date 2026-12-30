# Roots, Modules and States

## Resources in modules

State holds every instance of the whole module tree (`module.a[0].module.b.aws_instance.x["k"]`),
so resources declared in child modules, at any depth and with `count` or
`for_each`, are matched like root ones.

Listing happens from the root module. If a provider is declared only in
child modules, a temporary `zz_tforphans_<pid>_override.tf` gives it a local
name (`tfo-<namespace>-<type>`) for the run (an override file, so it merges with the
root's own `required_providers`); no `terraform init` is needed. The listing
then uses the root's default provider configuration, which is what child
modules inherit anyway. A legacy module that configures its provider inside
itself is the exception: put a matching `list` block in your own
`*.tfquery.hcl` for it. Import blocks for such providers carry a comment,
because the root has to declare the provider (or the block has to move into
the module) before Terraform can import.

## Several roots and states

A resource counts as managed when any state holds it. Every state that
manages the same accounts has to be read, otherwise resources from the other
roots show up as unmanaged. The simplest way is to point `-state-roots` at
the checked-out repositories:

```sh
tforphans infra/aws/prod -state-roots ~/work/infra -state-roots ~/work/platform
```

`-state-roots` finds every root module in the tree (a directory with a
`backend` or `cloud` block, or local state in `terraform.tfstate` or
`terraform.tfstate.d`; child modules
and hidden, `vendor` and `testdata` directories are skipped) and reads the state of each of its
workspaces with `terraform state pull`. Terraform does the reading, so any
backend works: S3, GCS, azurerm, GitLab/http, HCP Terraform. Up to 8 roots
are read in parallel; `-state-parallelism N` (1 to 64) changes that, for
example to stay under a backend's request rate limit. A root that is not initialized, or whose state cannot
be read, is reported as a warning (an error with `-strict`), because its
resources may then show up as unmanaged; the coverage line names each unread
root with the line of the error that says why, and so does
`summary.unread_states` (`[{"root": ..., "error": ...}]`). A workspace that
fails does not drop the others: their states still count, and the warning
names the workspace. A `-state-roots` directory that yields no root at all (an empty
checkout, Terragrunt units without `-terragrunt`) is listed in `summary.unread_states` with an error
starting `no_roots_found`: the coverage is incomplete, `-strict` exits 1 and `adopt` refuses. Directories that cannot be read are skipped with a
warning, and so is a directory without a backend found where a `.tf` or
`.tf.json` file cannot be read or parsed (a broken symlink, a stray `}`):
it may be a root, so it counts as an unread state. More than `-max-roots` root modules (200 by default) stop the run
before terraform starts in any of them: a wrong path (`..` relative to a
config file somewhere else) can otherwise reach a whole home directory. `-init` runs `terraform init` in
uninitialized roots first; it creates `.terraform` there and may write a
lock file, so it is opt-in. A shared `TF_PLUGIN_CACHE_DIR` makes it fast; terraform does not promise
that the cache is safe for parallel installs, so tforphans runs one `init`
at a time, also while it reads states in parallel.
Terraform keeps a root's backend settings in its data directory: with a
partial backend configuration (`backend "s3" {}` and `-backend-config` at
init) a root that shares it with another would silently read the other's
state. When two roots end up in one data directory (an absolute
`TF_DATA_DIR`, or a relative one such as `../shared` for sibling roots),
the run stops before terraform starts; a path inside each root
(`.terraform-x`) works.
Reading a root needs working credentials for its backend (S3, GCS, ...);
a root whose backend rejects them is skipped with a warning.

States can also be given one by one:

```sh
tforphans infra/network infra/apps \
  -state https://gitlab.example.com/api/v4/projects/18/terraform/state/legacy \
  -state old.tfstate
```

`-state` takes a file, `-` for stdin, an https URL or an S3 object or prefix
(below). URLs are read with
`TF_HTTP_USERNAME` and `TF_HTTP_PASSWORD` (or the URL's user info), like
Terraform's http backend (GitLab managed state included), so these
credentials go to every URL given. Plain http needs `-allow-http` and never
carries credentials, since state read over it could be altered in transit.
State must be raw state (`terraform state pull`), not `terraform show -json`.

### States in S3

`-state s3://BUCKET/KEY` reads one object of an S3 backend, and a prefix
reads every state under it, without terraform and without the root modules:

```sh
tforphans -no-query -scan cloudflare -state s3://acme-tfstate/cloudflare/
tforphans infra/apps -state s3://acme-tfstate/
```

A source is a prefix when it ends in `/` or names only the bucket. Every
object under it whose key ends in `.tfstate` is read, workspaces
(`env:/NAME/...`) included; other objects are counted in a note, and a state
stored under another key is given as `-state s3://BUCKET/KEY`. A prefix
with no state is an error (more likely a typo than an empty environment),
as is a listing that fails or holds more than `-max-roots` states (200 by
default). An object that cannot be read is an unread state, as with
`-state-roots`, and the others still count. Objects are read
`-state-parallelism` at a time, each limited by `-max-state-size` and
`-source-timeout`; only the latest version is read.

The key is taken as written, like the `key` of the s3 backend: no
percent-decoding, and `?` or `#` are part of it.

Credentials are the AWS SDK defaults, as for Terraform's s3 backend:
`AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`, `AWS_PROFILE` (SSO profiles
included), web identity, ECS and EC2 roles. Reading needs `s3:ListBucket`
on the bucket (for a prefix), `s3:GetObject` on the states, and
`kms:Decrypt` for SSE-KMS. The bucket's region is looked up with an
anonymous `HeadBucket`, so `AWS_REGION` need not match it. Another S3
service (MinIO, Ceph, Cloudflare R2) is set with `AWS_ENDPOINT_URL_S3` or
`AWS_ENDPOINT_URL` (or `endpoint_url` in the AWS config) and addressed
path-style; its CA with `AWS_CA_BUNDLE`. An http endpoint needs
`-allow-http`. `s3://` sources are accepted only on the command line, like
https ones.

## Terragrunt

`-terragrunt` makes `-state-roots` read Terragrunt units too: every
directory with a `terragrunt.hcl`, such as `live/prod/app` under a
`root.hcl`, except a parent: one with no `terraform` block, no `include`
and no `.tf` files of its own that a unit includes, with
`find_in_parent_folders()` or a literal path (a legacy top-level
`terragrunt.hcl`). A parent included some other way is taken for a unit
and shows as an unread state. The other way round, a unit that other units
include as well, with all its configuration generated (no `terraform`
block, no `.tf` files in a fresh checkout), cannot be told from a parent:
it is taken for shared configuration, a `note:` names it, and
`-terragrunt-unit DIR` (`terragrunt-unit:` in a config file) reads it as a
unit. Until you say which it is, the file is an unclassified gap
(`summary.unclassified_terragrunt`): discovery is incomplete and `-strict`
fails. `-terragrunt-parent DIR` (command line only, repeatable) confirms
that it really is shared configuration. tforphans never runs terragrunt to tell the two apart. Each unit's state is read with
`terragrunt run -- state pull` (Terragrunt 0.73 or newer in `PATH`; tested
with 1.1.6), which renders the backend the unit's configuration describes,
so remote state blocks, `generate` and includes all work. Terragrunt
initializes a unit before reading it: it fetches the module source and
providers into `.terragrunt-cache` next to `terragrunt.hcl`, as any
terragrunt command does. Units are read in parallel, but their inits run one
at a time, together with the inits of `-init` (a shared plugin cache is not
safe for concurrent installs): tforphans gives itself to terragrunt as its
terraform (`TG_TF_PATH`), runs the terraform of `-terraform` for it, and
waits for the turn before `init`. Time spent waiting for that turn does not
count against `-source-timeout`. On Windows, where a cancel cannot stop
the processes terragrunt starts, units are read one at a time, and once a
unit is stopped (`-source-timeout`), no further init runs in that run. Terragrunt
also evaluates the units' HCL, which can run commands (`run_cmd`, hooks):
the flag is opt-in and accepted only on the command line, like `-plugin`. It runs the terraform of
`-terraform`. A `terragrunt.hcl` that cannot be read or parsed is an
unread state (coverage incomplete, `adopt` refuses), not a missing unit. A
unit cannot be a root argument as well: terraform query would read the
backend of its `.tf` files, not the one terragrunt renders.

```sh
tforphans -no-query -scan cloudflare -state-roots live -terragrunt
```

Units are read as states only: their modules are not queried, and `-refresh`
does not apply to them. Workspaces are not used by units and are not
listed.

[Back to the README](../README.md) · [All guides](README.md)
