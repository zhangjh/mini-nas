#!/bin/bash
set -e

usage() {
  cat <<EOF
Usage: $(basename "$0") <tag> [--force|-f]

Create an annotated tag and push it to trigger the Release workflow.

Arguments:
  tag         Version (e.g. 1.0.6 or v1.0.6); the APK versionName follows it
  --force, -f Overwrite existing tag locally and remotely

Examples:
  $(basename "$0") 1.0.6
  $(basename "$0") v1.0.6 --force

The pushed tag triggers the Release workflow, which derives versionName /
versionCode from the tag. To build a specific version without tagging, run
the Release workflow manually from the Actions page with a version input.
EOF
  exit 0
}

TAG=$1
FORCE=false

if [ -z "$TAG" ]; then
  usage
fi

case "$2" in
  --force|-f) FORCE=true ;;
  --help|-h)  usage ;;
esac

# Normalise: "1.0.6" -> "v1.0.6". The Release workflow derives the APK
# versionName from this tag (`v` is stripped), so the tag must be a plain
# semantic version.
TAG="${TAG#v}"
TAG="v$TAG"

if ! [[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.-]+)?$ ]]; then
  echo "Error: invalid version '$1', expected something like v1.0.6"
  exit 1
fi

if ! git rev-parse --git-dir > /dev/null 2>&1; then
  echo "Error: not in a git repository"
  exit 1
fi

if git tag -l "$TAG" | grep -q "^$TAG$"; then
  if [ "$FORCE" = false ]; then
    echo "Error: tag '$TAG' already exists. Use --force to overwrite."
    exit 1
  fi
  echo "Warning: tag '$TAG' exists locally, will overwrite."
fi

TMPFILE=$(mktemp)
cat > "$TMPFILE" <<EOF
# Release $TAG

Changes:

EOF

${EDITOR:-vi} "$TMPFILE"

NOTES=$(cat "$TMPFILE")
# The template always contains a "# Release ..." heading, so judge emptiness
# by the body only — otherwise the guard below never fires.
BODY=$(printf '%s\n' "$NOTES" | grep -v '^[[:space:]]*#' || true)
if [ -z "$(printf '%s' "$BODY" | tr -d '[:space:]')" ]; then
  echo "Error: release notes cannot be empty (write at least one line)"
  rm -f "$TMPFILE"
  exit 1
fi

echo ""
echo "=== Release Notes ==="
echo "$NOTES"
echo "====================="
echo ""

read -r -p "Create and push tag '$TAG'? [Y/n] " CONFIRM
if [ "$CONFIRM" = "n" ] || [ "$CONFIRM" = "N" ]; then
  echo "Cancelled."
  rm -f "$TMPFILE"
  exit 0
fi

if [ "$FORCE" = true ] && git tag -l "$TAG" | grep -q "^$TAG$"; then
  git tag -d "$TAG"
  git push origin ":refs/tags/$TAG" 2>/dev/null || true
fi

git tag -a "$TAG" -F "$TMPFILE"
git push origin "$TAG"

rm -f "$TMPFILE"
echo "Done! Tag '$TAG' pushed. View the build at:"
REPO_URL=$(git remote get-url origin | sed -E 's#^.*[/:]([^/]+/[^/]+)\.git$#\1#')
echo "  https://github.com/$REPO_URL/actions"
