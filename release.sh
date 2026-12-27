#!/bin/bash
# Makes a release the installed apps can update to.
#
#   ./release.sh                    builds dist/whatsuplite.exe and signs dist/update.json, for the version in update.go
#   ./release.sh publish NOTES.md   puts both on GitHub as that version's release, and checks what people get
#
# WHATSUPLITE_SIGN is a command that reads a message from stdin and prints its Ed25519 signature in base64. The public
# half of its key has to be in update.go. The secret half stays off GitHub: it is what the apps trust.
set -euo pipefail
cd "$(dirname "$0")"
die() { echo "release: $*" >&2; exit 1; }
for tool in git go gh curl openssl xxd base64 sha256sum cmp; do command -v $tool >/dev/null || die "needs $tool"; done
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT

# note EXE VERSION prints update.json. The signed text is the one in updateNote.signed.
note() {
  sha=$(sha256sum <"$1" | cut -d' ' -f1); size=$(wc -c <"$1" | tr -d ' ')
  printf 'whatsuplite update v1\n%s\n%s\n%s\n' "$2" "$sha" "$size" >"$work/message"
  sig=$(eval "$WHATSUPLITE_SIGN" <"$work/message" | tr -d '\r\n')
  printf '{"version":"%s","sha256":"%s","size":%s,"sig":"%s"}\n' "$2" "$sha" "$size" "$sig"
}

# keys_of COMMIT prints the keys that version of the app trusts.
keys_of() { git show "$1:update.go" 2>/dev/null | sed -n 's/^\tupdateKeys *= "\([^"]*\)".*/\1/p'; }

# trusted KEYS checks the signature on the last note against those keys.
trusted() {
  local key
  printf %s "$sig" | base64 -d >"$work/sig"
  for key in $1; do
    { printf '302a300506032b6570032100' | xxd -r -p; printf %s "$key" | base64 -d; } >"$work/key"
    openssl pkeyutl -verify -pubin -keyform DER -inkey "$work/key" -rawin -in "$work/message" -sigfile "$work/sig" >/dev/null 2>&1 && return
  done
  return 1
}

[ -n "${WHATSUPLITE_SIGN:-}" ] || die "set WHATSUPLITE_SIGN"
if [ "${1:-}" = note ]; then # for trying updates out with test builds, which have a key of their own
  note "$2" "$3" >"$work/note"
  ! trusted "$(keys_of HEAD) $(sed -n 's/^\tupdateKeys *= "\([^"]*\)".*/\1/p' update.go)" || die "that is the real key: every app would take this file"
  cat "$work/note"; exit
fi

# The installed apps can't be repaired from here. What they are given has to keep them able to take the next version, so
# everything that decides about that is checked first.
[ -z "$(git status --porcelain)" ] || die "commit first: the build has to match a commit"
version=$(sed -n 's/^\tversion *= "\([^"]*\)".*/\1/p' update.go)
[[ $version =~ ^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}$ ]] || die "the version in update.go isn't x.y.z: '$version'"
latest=$(gh release view --json tagName --jq .tagName); latest=${latest#v}
[ -n "$latest" ] || die "can't tell which version is out"
[ "$version" != "$latest" ] && [ "$(printf '%s\n%s\n' "$latest" "$version" | sort -V | tail -1)" = "$version" ] || die "$version isn't higher than $latest, which is out; raise the version in update.go"
home=$(sed -n 's/^const githubReleases = "\(.*\)"$/\1/p' update.go)
curl -fsSL -o /dev/null "$home/latest" || die "update.go looks for releases at '$home', and nothing is there"
[ "$home" = "$(gh repo view --json url --jq .url)/releases" ] || die "update.go looks for releases at '$home', which isn't this repo"
grep -q $'^\tupdateFrom *= githubReleases\\b' update.go || die "updateFrom isn't githubReleases: is a test address left in?"
grep -q $'^\trelease *= ""' update.go || die "the variable 'release' is gone from update.go, so this build would never update itself"

git fetch -q --tags origin
go vet .
go build -ldflags "-H windowsgui -s -w -X main.release=yes" -o dist/whatsuplite.exe .
go version -m dist/whatsuplite.exe >"$work/build"
grep -q "vcs.revision=$(git rev-parse HEAD)" "$work/build" && grep -q "vcs.modified=false" "$work/build" || die "the exe isn't built from this commit"
note dist/whatsuplite.exe "$version" >dist/update.json
[ ${#sig} = 88 ] || die "a signature is 88 characters of base64, this is ${#sig}"
trusted "$(keys_of HEAD)" || die "the signature doesn't match a key in update.go"
# Someone who was away goes straight from an old version to this one, so every version that updates itself has to trust it.
for tag in $(git tag -l 'v*'); do
  git cat-file -e "$tag:update.go" 2>/dev/null || continue
  trusted "$(keys_of "$tag")" || die "$tag doesn't trust this key, and whoever has it would never get another update"
done
echo "$version, signed: $sha"

[ "${1:-}" = publish ] || exit 0
notes=$(realpath "$2")
[ "$(git rev-parse HEAD)" = "$(git ls-remote origin refs/heads/main | cut -f1)" ] || die "push main first"
# A draft until both files are up, so no app finds a release with half of them.
gh release create "v$version" dist/whatsuplite.exe dist/update.json --draft --target "$(git rev-parse HEAD)" --title "WhatsUpLite $version" --notes-file "$notes"
gh release edit "v$version" --draft=false --latest
for i in 1 2 3 4 5 6; do curl -fsSL "$home/latest/download/update.json" 2>/dev/null | cmp -s - dist/update.json && break; sleep 5; done
curl -fsSL "$home/latest/download/update.json" | cmp - dist/update.json
curl -fsSL "$home/download/v$version/whatsuplite.exe" | cmp - dist/whatsuplite.exe
echo "published, and what GitHub hands out is what was signed"
