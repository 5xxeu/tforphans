#!/bin/sh
# tforphans plugin for HashiCorp Vault, whose provider has no list
# resources. Prints auth methods, auth roles, secret engines and ACL policies
# as JSON lines.
#
# Needs the vault CLI (VAULT_ADDR, VAULT_TOKEN, ...) and jq. Usage:
#   tforphans -no-query -state <vault state> -plugin examples/plugins/vault.sh
#
# Vault state does not record the Vault address, so names are marked
# "unverified": they match state only as unverified unless -plugin-cluster-states
# says that the states given belong to this Vault.
#
# Names come from Vault and are treated as data: every JSON line is built by
# jq from --arg values, never by the shell or sed.
set -eu

for dependency in jq vault; do
	if ! command -v "$dependency" >/dev/null 2>&1; then
		printf '%s\n' "vault plugin: $dependency not found in PATH" >&2
		exit 127
	fi
done

# vault stderr goes to a file of its own: mixed into stdout, a warning would
# make the JSON unreadable.
err=$(mktemp) || exit 1
trap 'rm -f "$err"' EXIT
trap 'exit 1' HUP INT TERM

# target: host and port of VAULT_ADDR, nothing else (no scheme, user, path or
# query). A baseline then does not take a policy "ci" of another Vault for
# the one it knew.
target=$(printf '%s' "${VAULT_ADDR:-}" | sed -E 's#^[A-Za-z][A-Za-z0-9+.-]*://##; s#^[^@/]*@##; s#[/?\#].*$##' | tr 'A-Z' 'a-z')
printf '%s' "$target" | grep -Eq '^[]a-z0-9._:[-]+$' || target=

# VAULT_NAMESPACE: the vault CLI reads one namespace per run, and policy "ci"
# of two namespaces of one server are two objects. It joins the target as
# "_ns_<hex of the name>": hex keeps the case and any character, and the
# result stays a valid target (no slash, no secret). The root namespace adds
# nothing. A name too long for a target leaves the target empty.
ns=$(printf '%s' "${VAULT_NAMESPACE:-}" | sed -E 's#^/+##; s#/+$##')
if [ -n "$target" ] && [ -n "$ns" ]; then
	hex=$(printf '%s' "$ns" | od -An -v -tx1 | tr -d ' \n')
	candidate="${target}_ns_$hex"
	# 260 characters is the longest target tforphans accepts.
	if [ "${#candidate}" -le 260 ]; then target=$candidate; else target=; fi
fi

# withtarget: add "target" to every JSON line on stdin.
withtarget() {
	jq -c --arg tg "$target" 'if $tg != "" then .target = $tg else . end'
}

# resource TYPE ID: one resource line.
resource() {
	# Captured first: sh has no pipefail, and set -e must see a jq failure.
	line=$(jq -nc --arg t "$1" --arg id "$2" '{type: $t, identity: {id: $id}, display_name: $id, import_id: $id, unverified: true}')
	printf '%s\n' "$line" | withtarget
}

fail() {
	jq -nc --arg e "$1" '{error: $e}'
}

# jq -s runs even on a blank response. Require one document before
# applying filters that can legitimately select no resources.
# Every mount must be an object with a non-empty string type: a damaged
# entry would otherwise fall into the generic case and lose its roles.
entries='if length == 1 and (.[0].data | type == "object")
		and (.[0].data | all(.[]; type == "object" and (.type | type == "string" and length > 0)))
	then .[0].data | to_entries[]
	else error("expected one response with a data object of mounts that have a type") end'
names='if length == 1 and (.[0] | type == "array") and (.[0] | all(.[]; type == "string" and length > 0))
	then .[0][]
	else error("expected one array of names") end'

# emit WHAT JSON FILTER [JQ ARGS]: the lines FILTER makes of JSON, or, if
# jq fails, an error line and nothing else (sh has no pipefail, so its
# status is checked here).
emit() {
	what=$1 in=$2
	shift 2
	if lines=$(printf '%s' "$in" | jq -sc "$@" 2>"$err"); then
		[ -z "$lines" ] || printf '%s\n' "$lines" | withtarget
	else
		fail "$what: unexpected output: $(cat "$err")"
	fi
}

# roles PATH TYPE: the roles of an auth mount, or an error line.
roles() {
	if out=$(vault list -format=json "auth/$1/role" 2>"$err"); then
		emit "list auth/$1/role" "$out" --arg p "$1" --arg t "$2" \
			"$names"' | ("auth/" + $p + "/role/" + .) as $id | {type: $t, identity: {id: $id}, display_name: $id, import_id: $id, unverified: true}'
		return
	fi
	case $(cat "$err") in
	*"No value found"*) ;; # no roles
	*) fail "list auth/$1/role: $(cat "$err")" ;;
	esac
}

if auth=$(vault read -format=json sys/auth 2>"$err"); then
	# One compact JSON object per line; jq escapes anything inside names.
	if mounts=$(printf '%s' "$auth" | jq -sc "$entries"' | select(.value.type != "token")
		| {path: (.key | rtrimstr("/")), type: .value.type}' 2>"$err"); then
		printf '%s\n' "$mounts" |
			while IFS= read -r mount; do
				[ -n "$mount" ] || continue
				path=$(printf '%s' "$mount" | jq -r .path)
				type=$(printf '%s' "$mount" | jq -r .type)
				case $type in
				jwt | oidc)
					resource vault_jwt_auth_backend "$path"
					roles "$path" vault_jwt_auth_backend_role
					;;
				kubernetes)
					resource vault_auth_backend "$path"
					roles "$path" vault_kubernetes_auth_backend_role
					;;
				approle)
					resource vault_auth_backend "$path"
					roles "$path" vault_approle_auth_backend_role
					;;
				*) resource vault_auth_backend "$path" ;;
				esac
			done
	else
		fail "read sys/auth: unexpected output: $(cat "$err")"
	fi
else
	fail "read sys/auth: $(cat "$err")"
fi

if out=$(vault read -format=json sys/mounts 2>"$err"); then
	emit "read sys/mounts" "$out" "$entries"'
		| select(.value.type | IN("system", "cubbyhole", "identity") | not)
		| (.key | rtrimstr("/")) as $id
		| {type: "vault_mount", identity: {id: $id}, display_name: $id, import_id: $id, unverified: true}'
else
	fail "read sys/mounts: $(cat "$err")"
fi

if out=$(vault policy list -format=json 2>"$err"); then
	emit "list policies" "$out" "$names"' | select(. != "default" and . != "root")
		| {type: "vault_policy", identity: {id: .}, display_name: ., import_id: ., unverified: true}'
else
	fail "list policies: $(cat "$err")"
fi

printf '%s\n' '{"done": true}'
