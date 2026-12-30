# JSON Output

`tforphans doctor -format json` has a separate diagnostic schema described in
[Readiness diagnostics](doctor.md#json-schema-version-1).

`-format json` prints one object. `schema_version` (now `1`) goes up when a
field is removed or changes its type or meaning, so a consumer can refuse a
format it does not know; new fields do not change it.

Terms: `orphans` in JSON are what the text output calls unmanaged
resources (live, and in none of the states read). String fields that do not
apply to an object (`provider`, `provider_source`, `undeclared_provider`,
`list_address`, `display_name`) are present with the value `""`, not
left out, so a consumer can read every key without checking for it.

- `orphans`, `uncertain`: objects with `type`, `identity` (the keys state is
  matched on), `display_name`, `scope` (where it lives, `-scan` and some
  list resources), `target` (omitted when empty: host and port of the
  server a plugin or `-scan proxmox` read; a baseline never calls a finding
  of another target known), `import_id`, `provider` (local name in the root),
  `provider_source`, `undeclared_provider` (the provider address when
  only child modules declare it, not the root module; empty otherwise),
  `list_address`, `source` (root, `-scan NAME` or
  `pluginN`), `alt_types` (omitted when empty: other resource types whose
  state also counts for the object, such as the type's name in another
  provider), `attributes` (only with `-include-attrs`); `uncertain` adds
  `state_address`, the state instance it matched.
- `summary`: counters (`live`, `managed`, `managed_by_identity`,
  `uncertain`, `ignored`, `orphans`, `states`, `queried_types`,
  `api_not_enabled`, `strict_ignored`, `duplicate_ownership`,
  `possible_duplicate_ownership`, `duplicate_in_state`), `complete`,
  `states_complete`, `discovery_complete`, `coverage_level`, `unread_states`
  (`[{root, error, reason_code}]`; `reason_code` is `no_roots_found` for a `-state-roots` tree without any root and absent otherwise), `failed_sources` (`[{source, error, category}]`: a root,
  `-scan NAME` or `pluginN` that failed as a whole, with the `category`
  of the cause the failed queries use (`other` when none fits); the run exits 1 and
  its `listings` are marked incomplete; this includes a plugin that
  prints no resources, `error` lines or `{"done": true}`),
  `failed_queries` (`address`, `type`, `scope`,
  `root`, `category`, `message`), `skipped_types` (`type`, `reason`,
  `root`, `excluded`: left out on purpose or without any listing),
  `warnings`, `notes`, `providers_without_list`, `by_type` and `by_scope`
  (counters per type and per scope), `coverage` (`type`, `scope`,
  `status` complete/incomplete/skipped, `reasons`, `live`).
  `listings` is an optional sorted list of actual listing instances, described below.

Empty lists and zero counters marked above as optional may be left out.

## Stable reasons

`explain[].reason`, `summary.skipped_types[].reason` and baseline
`unverified_findings[].reason` have additive `reason_code`, optional `action`
and optional `missing_keys` (names only, sorted and unique). Human sentences
may change; use the [reason code reference](reasons.md) for the stable enum
and action semantics. Unknown codes must not be interpreted as success.

`summary.coverage[].reasons` remains an array of strings. Its optional
`reason_details` array pairs each string with `{reason, reason_code, action?,
missing_keys?}`, sorted by reason, then code and action. Distinct causes with
identical wording have separate entries; repeated causes merge their key names.
Rows without reasons omit it.
The `diff` command uses the same metadata on its unverified findings.
These additions keep `schema_version` at `1`.

## Explanations

With `-explain`, the top-level array `explain` has one entry per live
object in the order they were found: `type`, `identity`, `display_name`,
`scope`, `source`, `status` (`managed`, `uncertain`, `ignored` or
`unmanaged`) and `reason`, a sentence for people whose wording may change.
Managed and uncertain entries add `state_address` and `state_source` (the
root and workspace, or `-state` argument, it was read from); an ignored one
adds `rule`, the file and line or preset of the ignore rule and its text.
Without the flag the array is left out.

## Duplicate state ownership

The optional top-level arrays `duplicate_ownership` and `duplicate_in_state`
contain one entry per object and confidence/reason group (within one state
for `duplicate_in_state`). Each entry has `type`, `provider` (normalized provider
source), `identity` or the legacy `id`, `confidence` (`confirmed` or
`possible`), and `owners`. Confirmed entries omit `reason`; possible ones
use `partial_identity`, `no_identity`, `same_lineage_diverged`, or
`lineage_unknown`.

If any instance marks the legacy ID sensitive, `id` is `"(sensitive)"` and
`id_sensitive` is `true`.

An owner has `address`, `lineage` and `serial` (omitted when unknown), and
`sources`, the sorted list of equivalent state reads. Sources name a root
and workspace as in text output, a redacted `-state` argument, or `-` for
stdin. A serial of zero is known and is included. Several addresses within
one state can appear in a single ownership entry without multiplying the
object count. Legacy ID matches within one state have confidence `possible`
and reason `no_identity`, but still count as `duplicate_in_state`.

The summary adds `duplicate_ownership` (confirmed objects),
`possible_duplicate_ownership`, and `duplicate_in_state` counters, including
zeros. Ownership warnings do not change `summary.complete`, which describes
listing coverage. The schema stays at version `1`.

## Coverage rows and orphan fields

`-format json` prints the orphans (`orphans`), the uncertain objects with
the state address they matched (`uncertain`) and the summary: counts per
type (`summary.by_type`) and per scope (`summary.by_scope`: a zone or
account for `-scan cloudflare`, the project, account or subscription of
list results), skipped types, failed queries with their `category` and
`scope`, states not read (`summary.unread_states`) and whether the run
checked everything (`summary.complete`). `summary.coverage` has one row per
type and scope:

```json
{"type": "cloudflare_dns_record", "scope": "zone example.com", "status": "complete",
 "live": 12, "managed": 10, "uncertain": 0, "ignored": 0, "orphans": 2}
{"type": "cloudflare_dns_record", "scope": "zone example.org", "status": "incomplete",
 "reasons": ["permission denied"], "live": 0, ...}
```

`status` is `complete`, `incomplete` (with the failure categories in
`reasons`, or `skipped: <reason>` and a scope `root <dir>` for a type that
needed a check there) or `skipped` (left out on purpose or cannot be
listed; `reasons` says why). Every scope that was read has a row, also one
without objects of the type. A row without `scope` stands for the type as
a whole: a type listed without results, or a failure that concerns every
scope. Only listings that ran count: a list block with `for_each = {}`
checks nothing. Each orphan has a `scope`
such as `zone example.com` when it is known. Every orphan has the same keys,
so some are empty by design: `import_id` is empty when the import block uses
the resource identity (everything `terraform query` lists; `adopt` writes
`identity = {...}` then), and `provider` is empty for the provider's default
configuration (it holds an alias such as `aws.prod` otherwise). `-include-attrs
labels,creation_timestamp` adds those attributes to each orphan (to see how
old an object is, or who owns it); attributes can hold secrets, so ask only
for what you need. `-format summary` prints only tables of
counts per type (with the coverage of each type) and per scope, those with
unmanaged objects first, and the types not fully listed by cause.

## Baselines and diff

`-baseline FILE` reads a previous JSON report from a local path, with the
1 GiB limit and the same `schema_version` as the current report. It requires
one JSON object with an `orphans` array. Each current orphan adds `baseline`:
`"new"` or `"known"`. Without the flag, neither these annotations nor the
top-level `baseline` object is emitted. Summary counters still include all
current findings. The extra object is:

```json
{"new": 3, "known": 40, "resolved": 2, "unverified": 5,
 "resolved_findings": [], "unverified_findings": []}
```

During a run, which sees every live object, a missing finding that the
same listing returned again (same `source` and `list_address`, the same
fingerprint and equal confirmed listing `scope` maps in both reports; never
for plugins) says what became of it in
`transition`: `became_managed`
(resolved, with the `state_address` that manages it now), `ignored`
(resolved, with the ignore `rule`) or `uncertain` (unverified, reason
`now uncertain`: state matches it without confirming the account or
cluster). These take precedence over the listing rules below. A finding
resolved by those rules gets `no_longer_found`. `tforphans diff` has only
the two reports and sets no `transition`; it reads `uncertain` of the new
report, so a finding that moved there is unverified (`now uncertain`), not
resolved, and the `type_filtered` mark of the listings (below).

`summary.environment` holds the `-environment` name and is omitted without
it. When the baseline's name differs from the current one (also when only
one of them has a name), the object adds `"environment_changed": true`,
every current orphan is `"new"` and every old finding is unverified with
reason `environment changed`. `diff` then adds
`"environment": {"old": "...", "new": "..."}`, present whenever either
report has a name.

The arrays contain the old findings' `type`, `identity`, `scope`,
`provider_source`, `display_name`, `import_id`, `source` and `list_address`;
`unverified_findings` also has `reason`. Findings match by type, JSON identity,
exact scope and compatible provider family, with an unknown provider matching
any family. An empty identity uses `import_id`. Names and addresses do not
participate. Without both identity and import ID, a current finding is always
new and an old finding stays unverified (`identity and import_id missing`).
A missing finding is resolved only when OLD has listing evidence matching its
`source` and `list_address`, and NEW has the same listing address and source,
a compatible provider family, `complete: true`, the same fingerprint and equal
confirmed listing `scope` maps.
Coverage rows and scopes of returned objects do not decide resolution.
Plugin findings whose source matches `plugin` followed by digits always stay
unverified (`plugin results cannot be verified`). Other roots, including
`plugin-infra`, use the normal listing rules.

A missing `list_address` or absent matching OLD listing gives `no listing evidence`,
as does OLD evidence without a fingerprint. No matching NEW listing gives
`not listed this run`. An incompatible provider family gives
`listed by another provider`, then an unfinished or failed listing gives
`listing incomplete`, then a different fingerprint gives
`listing configuration changed`, then an absent scope on either side gives
`listing scope not confirmed`, then unequal scopes give `listing scope changed`.
An empty provider is compatible with any provider family. Older reports without listing evidence cannot prove resolution.

`tforphans diff -format json OLD.json NEW.json` uses the same rules and emits:

```json
{"schema_version": 1, "added": [], "resolved": [], "unverified": [],
 "counters": {"live": {"old": 1, "new": 2}},
 "coverage_changes": [{"type": "aws_instance", "scope": "account a",
                       "old": "complete", "new": "incomplete"}],
 "complete": {"old": true, "new": false}}
```

`schema_version` is the version of the report format, as in a run's report.
`added` contains NEW's orphan objects. `resolved` and `unverified` use the
baseline finding fields above. All seven counters are always included:
`live`, `managed`, `uncertain`, `ignored`, `orphans`, `states`, `queried_types`.
Coverage changes compare status by type and scope; `"absent"` means the row
exists only in the other file. No Terraform process runs.

## Types nothing lists

`summary.unlisted_types`, omitted when empty, lists resource types found in
the states whose provider was queried (its schema read, or results came
from it) but which no listing covered: `type`, `provider` (family) and
`instances`, most instances first. tforphans never checks objects of these
types, so an unmanaged one would not show up. Types left out with `-types`
or `-exclude-types`, and those of providers that create no remote object
(random, null, local, ...), are not listed. A note on stderr names the
first eight; it does not make coverage incomplete.

## Provider coverage and completeness

`summary.providers`, omitted when no provider schema was read, contains
`provider` (the schema's source address), `resource_types`, `list_types` and
`queried_types`. Rows are sorted by provider. Across roots, schema counts use
the maximum and queried types use the distinct union. With `-no-query` this
array is omitted.

`summary.listings`, omitted when no listing ran, contains one record per
listing instance that actually started:

```json
{"source": "infra", "address": "list.google_compute_instance.tfo_google_google_compute_instance[\"project=prod\"]",
 "provider": "hashicorp/google", "type": "google_compute_instance",
 "complete": true, "fingerprint": "<64 hex characters>",
 "scope": {"project": "prod", "region": "", "zone": ""}}
```

- `type_filtered`, only when true: `-types` or `-exclude-types` left the
  type's objects out of this run, so the listing says nothing of them. A
  baseline comparison (and `diff`) leaves such findings unverified
  (`type_filtered`) instead of resolved.
- `source` matches the resource's `source`: its root name or `-scan NAME`.
- `address` matches the resource's `list_address`, including its `for_each`
  instance key. Scans use the data source address and scope instance key,
  such as `data.cloudflare_dns_records.by_zone_id["zone-id"]`.
- `provider` is the normalized compatible family, so `hashicorp/google-beta`
  becomes `hashicorp/google`.
- `type` is the resource type returned by this listing.
- `complete` means this instance finished without a failure counted against
  it. Failures suppressed by `-strict-ignore` still make it false. A failure
  on a whole block counts against its instances.
- `scope` is an optional map of confirmed identity strings read during the run.
  AWS records `account_id` and `region`, Google (including google-beta) records
  `project`, `region` and `zone`, AzureRM records `subscription_id` and `tenant_id`.
  Empty strings are valid. Cloudflare scans with a parent record its globally
  unique `account_id` or `zone_id`. Other listings and failed identity reads omit
  this field. Older reports without it leave missing findings unverified once.
- `fingerprint` is the hex SHA-256 of canonical JSON containing the block's
  configuration as written, instance key and provider configuration reference
  (local name or alias). User `.tfquery.hcl` blocks use their exact source
  bytes from HCL ranges; generated blocks use their generated block text.
  Query fingerprints also include the root's selected workspace, from
  `TF_WORKSPACE`, the Terraform data directory's `environment` file, or `default`.
  Scan fingerprints also include the scan name, data source block text and
  scope key, including scan scope restrictions. Any `-arg` value included in
  generated text is therefore covered.

Fingerprints do not include the evaluated values of variables, locals or
data sources, or the provider configuration body. Keep these consistent
between reports. Records are sorted by source, address and type. A root
whose query did not run and a block with no started instances have no records.
`summary.coverage` and provider counts retain their existing meaning.

`summary.states_complete` is true when no state was unread.
`summary.discovery_complete` describes listing coverage, including requested
root queries that could not start. With `-no-query`, an unread state affects
only `states_complete`. Both are always present. `summary.complete` retains its
meaning: both state reading and discovery were complete.
`summary.coverage_level` is always present: `full` (complete and every resource
type of the states can be listed), `partial` (anything less, including unlisted
types or types of a provider this run did not ask: `summary.unqueried_types`,
omitted when empty), or `unsupported` (nothing could be listed).
`-strict-unlisted` exits `1` while `summary.unlisted_types` or
`summary.unqueried_types` is not empty.
`summary.unclassified_terragrunt`, omitted when empty, lists terragrunt.hcl files
taken for shared configuration that were not confirmed with `-terragrunt-parent`;
discovery is then not complete.
`summary.refresh_failed`, omitted when empty, lists the states whose `-refresh`
failed and whose stored state was read instead (identities not refreshed);
discovery is then not complete. Uncertain matches
still fail `-strict` independently.

## Expected scopes

`summary.expected`, omitted without `-expect`, has one record per expected
scope, in the order given (an entry's combinations in the order of its keys
and values):

```json
{"scope": {"account_id": "111111111111", "region": "eu-west-1"},
 "status": "missing", "listings": 0,
 "reason_code": "expected_scope_missing"}
```

- `scope` is the expected scope as KEY=VALUE pairs, matched against
  `summary.listings[].scope`: a listing counts when its scope holds every pair.
- `status` is `confirmed` (at least one such listing is `complete`),
  `incomplete` (there are such listings, none complete) or `missing` (none).
- `listings` counts the listings whose scope holds every pair.
- `reason_code` is `expected_scope_incomplete` or `expected_scope_missing`;
  confirmed records omit it (see [reasons](reasons.md)).

A record that is not confirmed makes `summary.discovery_complete` and
`summary.complete` false.

[Back to the README](../README.md) · [All guides](README.md)
