#!/bin/sh
# Synced from cplieger/ci/configs/collect-licenses.sh. Change it there.

# Copy the license texts an image redistributes into its /usr/share/licenses tree.
#   collect-licenses.sh --name IMAGE [--out DIR] [--src DIR] [PACKAGE ...]
#     every linked Go module's license files, and the Go standard library's (under go/)
#   collect-licenses.sh --apk ROOT --manifest FILE [--out DIR]
#     every Alpine package installed under ROOT; run it under Alpine's /bin/sh (BusyBox
#     ash), because it sources each APKBUILD and dash cannot parse some of them
# A component with no license text fails the build rather than being skipped, because
# a missing notice is a redistribution breach and the fix is a human decision.
set -eu

OUT=/out/usr/share/licenses
NAME=""
SRC=.
APK=""
MANIFEST=""
go_opts=""
while [ $# -gt 0 ]; do
  case "$1" in
    --out)
      OUT="${2:?--out needs a directory}"
      shift 2
      ;;
    --src)
      SRC="${2:?--src needs a module directory}"
      go_opts=1
      shift 2
      ;;
    --name)
      NAME="${2:?--name needs an image name}"
      go_opts=1
      shift 2
      ;;
    --apk)
      APK="${2:?--apk needs an image root}"
      shift 2
      ;;
    --manifest)
      MANIFEST="${2:?--manifest needs a file}"
      shift 2
      ;;
    --)
      shift
      break
      ;;
    -*)
      printf 'collect-licenses: unknown option %s\n' "$1" >&2
      exit 2
      ;;
    *) break ;;
  esac
done
if [ -n "$APK$MANIFEST" ]; then
  if [ -n "$go_opts" ]; then
    printf 'collect-licenses: --apk does not take --name or --src\n' >&2
    exit 2
  fi
  if [ -z "$APK" ] || [ -z "$MANIFEST" ]; then
    printf 'collect-licenses: --apk ROOT and --manifest FILE go together\n' >&2
    exit 2
  fi
  if [ $# -gt 0 ]; then
    printf 'collect-licenses: --apk takes no package arguments, got: %s\n' "$*" >&2
    exit 2
  fi
  # Alpine mode. Each origin's texts come from the source archives its APKBUILD names at
  # the aports commit apk recorded (c:), fetched from Alpine's distfiles mirror (or, when it
  # answers 404, from the APKBUILD's own HTTPS URL) and
  # checked against that APKBUILD's sha512sums: every license-named file in them, at its
  # path in the folder holding the APKBUILD's builddir. The SPDX text of each id in its
  # packages' L: fields is added under spdx/. An origin whose source has no license file
  # and one of whose ids has no SPDX text fails the build.
  # gitlab.alpinelinux.org answers GitHub-hosted runners 418 (a bot filter); GitHub's
  # mirror of aports serves the same commits at the same paths.
  APORTS=${APK_LICENSES_APORTS:-https://raw.githubusercontent.com/alpinelinux/aports}
  DISTFILES=${APK_LICENSES_DISTFILES:-https://distfiles.alpinelinux.org/distfiles}
  SPDX=${APK_LICENSES_SPDX:-/usr/share/spdx/text}
  # The image runs its daemon as a non-root user, so every text and directory must be
  # world-readable whatever the build's umask or the tarball's modes.
  umask 022
  tab=$(printf '\t')

  db=$APK/lib/apk/db/installed
  for f in "$db" "$APK/etc/alpine-release" "$APK/etc/apk/arch" "$MANIFEST"; do
    if [ ! -f "$f" ]; then
      printf 'collect-licenses: %s does not exist\n' "$f" >&2
      exit 1
    fi
  done
  release=$(sed -n '1s/^\([0-9][0-9]*\.[0-9][0-9]*\).*/v\1/p' "$APK/etc/alpine-release")
  if [ -z "$release" ]; then
    printf 'collect-licenses: no Alpine release in %s\n' "$APK/etc/alpine-release" >&2
    exit 1
  fi
  # The image's arch, not a package's A:, which is noarch for a -doc or -data subpackage.
  arch=$(sed -n '1{/^[A-Za-z0-9_]\{1,\}$/p;}' "$APK/etc/apk/arch")
  if [ -z "$arch" ]; then
    printf 'collect-licenses: no arch in %s\n' "$APK/etc/apk/arch" >&2
    exit 1
  fi

  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  stage=$work/out
  mkdir -p "$stage"

  # One line per package: name, version, license, origin, aports commit.
  awk -v OFS="$tab" -v bad="$work/bad" '
    function flush() {
      if (p == "") return
      miss = ""
      if (v == "") miss = miss " V:"
      if (l == "") miss = miss " L:"
      if (o == "") miss = miss " o:"
      if (c == "") miss = miss " c:"
      if (miss != "") print p ":" miss > bad
      else print p, v, l, o, c
      p = v = l = o = c = ""
    }
    /^$/ { flush(); next }
    /^P:/ { p = substr($0, 3) }
    /^V:/ { v = substr($0, 3) }
    /^L:/ { l = substr($0, 3) }
    /^o:/ { o = substr($0, 3) }
    /^c:/ { c = substr($0, 3) }
    END { flush() }' "$db" >"$work/unsorted"
  if [ -s "$work/bad" ]; then
    printf 'collect-licenses: %s has packages with no field:\n' "$db" >&2
    sed 's/^/  /' "$work/bad" >&2
    exit 1
  fi
  LC_ALL=C sort "$work/unsorted" >"$work/pkgs"
  if [ ! -s "$work/pkgs" ]; then
    printf 'collect-licenses: %s lists no packages\n' "$db" >&2
    exit 1
  fi

  cut -f1 "$work/pkgs" | LC_ALL=C sort -u >"$work/installed"
  sed 's/^[[:space:]]*//; s/[[:space:]]*$//; /^$/d' "$MANIFEST" | LC_ALL=C sort -u >"$work/listed"
  # FILENAME, not NR == FNR, so an empty first file still counts as a file.
  unlisted=$(awk 'FILENAME == ARGV[1] { l[$0] = 1; next } !($0 in l)' "$work/listed" "$work/installed")
  unknown=$(awk 'FILENAME == ARGV[1] { i[$0] = 1; next } !($0 in i)' "$work/installed" "$work/listed")
  if [ -n "$unlisted$unknown" ]; then
    printf 'collect-licenses: %s does not match the packages installed under %s:\n' "$MANIFEST" "$APK" >&2
    [ -z "$unlisted" ] || printf '%s\n' "$unlisted" | sed 's/^/  installed but not listed: /' >&2
    [ -z "$unknown" ] || printf '%s\n' "$unknown" | sed 's/^/  listed but not installed: /' >&2
    exit 1
  fi

  # One APKBUILD per origin is read, so its packages must come from one build.
  split=$(cut -f4,5 "$work/pkgs" | LC_ALL=C sort -u | cut -f1 | uniq -d)
  if [ -n "$split" ]; then
    printf 'collect-licenses: packages of one origin were built from different aports commits:\n' >&2
    for origin in $split; do
      awk -F "$tab" -v o="$origin" '$4 == o { printf "  %s: %s %s\n", o, $1, $5 }' "$work/pkgs" >&2
    done
    exit 1
  fi

  # A 404 is a normal answer from the main tree (a community package) and from distfiles
  # (a source its nightly sync has not added yet), so only the community fetch retries
  # every error; the others retry curl's transient errors.
  fetch() { # fetch FILE URL [CURL_OPTION ...]
    fetch_file=$1
    fetch_url=$2
    shift 2
    curl -q -fsS --connect-timeout 10 --max-time 300 --retry 3 --retry-connrefused \
      --retry-delay 5 "$@" -o "$fetch_file" -- "$fetch_url"
  }

  # Only an HTTP 200 delivers an archive (a mirror's 3xx would hand on its redirect body).
  # On a miss, $code holds the status and $why it with curl's exit code; the caller names
  # the miss, so curl's own line is not printed.
  archive() { # archive FILE URL [CURL_OPTION ...]
    if code=$(fetch "$@" --globoff -w '%{http_code}' 2>/dev/null); then rc=0; else rc=$?; fi
    [ "$rc" != 0 ] || [ "$code" != 200 ] || return 0
    why="HTTP $code"
    [ "$rc" = 0 ] || why="$why, curl exit $rc"
    return 1
  }

  # Two different texts never share a path, so neither silently replaces the other; the
  # same bytes from two archives (icu's tarball and data zips) are one text.
  place() { # place SRC DEST
    if [ -e "$2" ]; then
      cmp -s "$1" "$2" && return 0
      printf 'collect-licenses: %s: two texts for %s\n' "$origin" "${2#"$stage/"}" >&2
      exit 1
    fi
    install -D -m 644 "$1" "$2"
  }

  unpack() { # unpack ARCHIVE DIR
    case "$1" in
      *.zip) unzip -n -q "$1" -d "$2" </dev/null ;;
      *) tar -xf "$1" -C "$2" ;;
    esac
  }

  missing=""
  d=$work/origin
  cut -f4 "$work/pkgs" | LC_ALL=C sort -u >"$work/origins"
  while IFS= read -r origin; do
    awk -F "$tab" -v o="$origin" '$4 == o' "$work/pkgs" >"$work/members"
    IFS="$tab" read -r pkg ver _ _ commit <"$work/members"
    rm -rf "$d"
    mkdir -p "$d"

    main=$APORTS/$commit/main/$origin/APKBUILD
    community=$APORTS/$commit/community/$origin/APKBUILD
    if fetch "$d/APKBUILD" "$main" 2>/dev/null; then
      repo=main
    elif fetch "$d/APKBUILD" "$community" --retry-all-errors; then
      repo=community
    else
      printf 'collect-licenses: %s: cannot fetch %s or %s\n' "$origin" "$main" "$community" >&2
      exit 1
    fi
    printf '%s\t%s\n' "$origin" "$repo" >>"$work/repos"
    # abuild sources an APKBUILD with these set; some read them at the top level.
    # shellcheck disable=SC2154  # pkgname, pkgver, pkgrel, source and sha512sums come from the APKBUILD
    if ! (
      set +eu
      cd "$d" || exit 1
      CARCH=$arch
      CBUILD=$arch-alpine-linux-musl
      CHOST=$CBUILD
      CTARGET=$CBUILD
      startdir=$d
      srcdir=$d/src
      pkgdir=$d/pkg
      export CARCH CBUILD CHOST CTARGET startdir srcdir pkgdir
      # shellcheck source=/dev/null
      . ./APKBUILD >/dev/null 2>"$d/source.err"
      set -f
      printf '%s\n' "${builddir:-$srcdir/$pkgname-$pkgver}" >builddir
      for s in $source; do printf '%s\n' "$s"; done >sources
      printf '%s\n' "$sha512sums" >sums
      printf '%s\n' "$pkgver-r$pkgrel" >version
    ) </dev/null || [ ! -s "$d/version" ]; then
      printf 'collect-licenses: %s: cannot read the APKBUILD at %s:\n' "$origin" "$commit" >&2
      sed 's/^/  /' "$d/source.err" >&2
      exit 1
    fi
    built=$(cat "$d/version")
    if ! awk -F "$tab" -v b="$built" '$2 == b { f = 1 } END { exit !f }' "$work/members"; then
      printf 'collect-licenses: %s: the APKBUILD at %s builds %s, but %s %s is installed\n' \
        "$origin" "$commit" "$built" "$pkg" "$ver" >&2
      exit 1
    fi

    bd=$(cat "$d/builddir")
    bd=${bd%/}
    inside=""
    case "$bd" in "$d/src" | "$d/src/"*) inside=1 ;; esac
    bdrel=${bd#"$d/src"}
    bdrel=${bdrel#/}
    # The folder holding builddir, not builddir itself, is the path root: icu builds in
    # icu/source while its LICENSE sits in icu/. Another archive's folder keeps its name.
    top=${bdrel%%/*}
    archives=0
    hasbd=""
    found=0
    while IFS= read -r s; do
      # abuild's own reading of a source entry (is_remote, filename_from_uri): the URL
      # follows the first "::", and the file is the base name of what precedes it; an
      # entry with no "::" is the URL, and its file the URL's last path part.
      uri=${s#*::}
      case "$uri" in http://* | https://* | ftp://*) ;; *) continue ;; esac
      file=${s%%::*}
      file=${file##*/}
      # abuild's default_unpack list: the package was built from these archives' files
      # only, and nothing else (a signature, a man page) is an archive.
      case "$file" in
        *.tar | *.tar.gz | *.tgz | *.tar.bz2 | *.tar.lz | *.tar.lzma | *.tar.xz | *.tar.zst | *.zip) ;;
        *) continue ;;
      esac
      if [ -z "$inside" ]; then
        printf 'collect-licenses: %s: its builddir %s is in none of its archives\n' "$origin" "$bd" >&2
        exit 1
      fi
      url=$DISTFILES/$release/$file
      via=""
      if ! archive "$d/$file" "$url"; then
        if [ "$code" != 404 ]; then
          printf 'collect-licenses: %s: cannot fetch %s (%s)\n' "$origin" "$url" "$why" >&2
          exit 1
        fi
        # The sha512 check below, from the pinned APKBUILD, decides what is used; HTTPS
        # alone keeps a redirect off plain-HTTP services.
        if ! archive "$d/$file" "$uri" -L --max-redirs 5 --proto =https --proto-redir =https; then
          printf 'collect-licenses: %s: cannot fetch %s: %s answered HTTP 404 and %s %s; distfiles adds new sources in its nightly sync, about 01:00 to 02:00 UTC, so re-run the job after it\n' \
            "$origin" "$file" "$url" "$uri" "$why" >&2
          exit 1
        fi
        via=${uri#*://}
        via=${via%%/*}
      fi
      want=$(awk -v f="$file" '$2 == f { print $1; exit }' "$d/sums")
      got=$(sha512sum "$d/$file" | cut -d' ' -f1)
      if [ -z "$want" ] || [ "$want" != "$got" ]; then
        printf 'collect-licenses: %s: %s does not match the APKBUILD'\''s sha512sums\n' "$origin" "$file" >&2
        exit 1
      fi
      [ -z "$via" ] || printf 'collect-licenses: %s: %s is not on distfiles, so it was fetched from its source URL on %s\n' "$origin" "$file" "$via" >&2
      # One archive at a time: abuild unpacks them all into one srcdir, where a later
      # archive's license file silently replaces an earlier one's at the same path.
      rm -rf "$d/src"
      mkdir "$d/src"
      if ! unpack "$d/$file" "$d/src" >"$d/unpack.err" 2>&1; then
        printf 'collect-licenses: %s: cannot extract %s:\n' "$origin" "$file" >&2
        sed 's/^/  /' "$d/unpack.err" >&2
        exit 1
      fi
      rm -f "$d/$file"
      archives=$((archives + 1))
      [ ! -d "$d/src/$bdrel" ] || hasbd=1
      # A license-named file at any depth: a library's own license often sits below the
      # root (lz4's lib/LICENSE), and REUSE projects keep theirs in LICENSES/.
      find "$d/src" -type f | awk -v OFS="$tab" -v src="$d/src" -v top="$top" '
        {
          path = substr($0, length(src) + 2)
          rel = path
          if (top != "" && index(path, top "/") == 1) rel = substr(path, length(top) + 2)
          n = split(rel, part, "/")
          base = toupper(part[n])
        }
        base ~ /^(LICENSE|LICENCE|COPYING|COPYRIGHT|NOTICE)/ \
          && base !~ /\.(C|H|GO|PL|PM|PY|SH|IN|AM|M4|TEX|TEXI)$/ { print path, rel; next }
        ("/" rel) ~ /\/LICENSES\// { print path, rel }' | LC_ALL=C sort >"$d/found"
      while IFS="$tab" read -r path rel; do
        place "$d/src/$path" "$stage/$origin/$rel"
        found=$((found + 1))
      done <"$d/found"
    done <"$d/sources"
    if [ "$archives" -gt 0 ] && [ -z "$hasbd" ]; then
      printf 'collect-licenses: %s: its builddir %s is in none of its archives\n' "$origin" "$bdrel" >&2
      exit 1
    fi

    cut -f3 "$work/members" | awk '{
      gsub(/[()]/, " ")
      for (i = 1; i <= NF; i++) {
        if ($i == "WITH") print "exception", $(++i)
        else if ($i != "AND" && $i != "OR") print "license", $i
      }
    }' | LC_ALL=C sort -u >"$d/ids"
    texts=0
    nospdx=""
    # An exception only adds permissions to its license, so its text ships when SPDX has
    # one, and its absence neither fails the origin nor counts as the origin's text.
    while read -r kind id; do
      case "$id" in
        *[!A-Za-z0-9.+-]*) ;;
        *)
          if [ -f "$SPDX/$id.txt" ]; then
            place "$SPDX/$id.txt" "$stage/$origin/spdx/$id.txt"
            [ "$kind" = exception ] || texts=$((texts + 1))
            continue
          fi
          ;;
      esac
      [ "$kind" = exception ] || nospdx="$nospdx $id"
    done <"$d/ids"
    if [ "$found" -eq 0 ] && { [ -n "$nospdx" ] || [ "$texts" -eq 0 ]; }; then
      missing="$missing
$origin ($(cut -f1 "$work/members" | tr '\n' ' ' | sed 's/ $//'); no SPDX text for:${nospdx:- any id, its license field names no license})"
    fi
    rm -rf "$d"
  done <"$work/origins"

  if [ -n "$missing" ]; then
    printf 'collect-licenses: no license text (no license file in the source, no SPDX text for an id) for:\n' >&2
    printf '%s\n' "$missing" | sed '/^$/d; s/^/  /' >&2
    exit 1
  fi
  # The fifth column names the exact source of each package, the aports commit apk recorded.
  awk -F "$tab" 'NR == FNR { repo[$1] = $2; next }
    { print $1, $2, $3, $4, "aports@" $5 "/" repo[$4] "/" $4 "/APKBUILD" }' \
    "$work/repos" "$work/pkgs" >"$stage/APK-MANIFEST"
  mkdir -p "$OUT"
  cp -Rp "$stage/." "$OUT/"
  packages=$(wc -l <"$work/pkgs")
  origins=$(wc -l <"$work/origins")
  files=$(find "$stage" -type f | wc -l)
  printf 'collect-licenses: %s packages, %s origins, %s files under %s\n' \
    "$((packages))" "$((origins))" "$((files))" "$OUT"
  exit 0
fi
case "$NAME" in
  '')
    printf 'collect-licenses: --name IMAGE is required\n' >&2
    exit 2
    ;;
  *[!A-Za-z0-9._-]*)
    printf 'collect-licenses: --name must be a single path component, got "%s"\n' "$NAME" >&2
    exit 2
    ;;
  go)
    printf 'collect-licenses: --name go would share the Go toolchain'\''s license directory\n' >&2
    exit 2
    ;;
esac
[ $# -gt 0 ] || set -- ./...
export GOWORK=off
case "$OUT" in /*) ;; *) OUT="$PWD/$OUT" ;; esac
cd "$SRC" || exit 2

modules=0
files=0
missing=""

# copy_files SRC_DIR DEST_DIR all|licenses: copy the regular files at SRC_DIR's root
# (all of them, or the license-family names only) into DEST_DIR; sets $copied.
copy_files() {
  copied=0
  for f in "$1"/*; do
    [ -f "$f" ] || continue
    if [ "$3" = licenses ]; then
      case "$(printf '%s' "${f##*/}" | tr '[:lower:]' '[:upper:]')" in
        *.GO) continue ;;
        LICENSE* | LICENCE* | COPYING* | NOTICE*) ;;
        *) continue ;;
      esac
    fi
    mkdir -p "$2"
    cp -f "$f" "$2/"
    copied=$((copied + 1))
  done
}

main_path=$(go list -m -f '{{.Path}}')
main_dir=$(go list -m -f '{{.Dir}}')

roots=$(go list -f '{{if eq .Name "main"}}{{.ImportPath}}{{end}}' "$@" | sed '/^$/d')
if [ -z "$roots" ]; then
  printf 'collect-licenses: no main package matches: %s\n' "$*" >&2
  exit 1
fi
# shellcheck disable=SC2086  # import paths carry no whitespace
deps=$(go list -deps -f '{{if not .Standard}}{{with .Module}}{{.Path}}|{{.Dir}}{{end}}{{end}}' $roots \
  | sed '/^$/d' | sort -u)

if [ ! -f "$main_dir/LICENSE" ]; then
  printf 'collect-licenses: %s has no LICENSE (the main module, at %s)\n' "$main_path" "$main_dir" >&2
  exit 1
fi
copy_files "$main_dir" "$OUT/$NAME" licenses
if [ -f "$main_dir/THIRD_PARTY_NOTICES.md" ]; then
  cp -f "$main_dir/THIRD_PARTY_NOTICES.md" "$OUT/$NAME/"
  copied=$((copied + 1))
fi
modules=$((modules + 1))
files=$((files + copied))

# Every Go binary links the standard library, whose BSD-3-Clause license asks a
# binary distribution to carry its notice; `go list -deps` above skips it.
goroot=$(go env GOROOT)
if [ ! -f "$goroot/LICENSE" ]; then
  printf 'collect-licenses: the Go toolchain at %s has no LICENSE\n' "$goroot" >&2
  exit 1
fi
mkdir -p "$OUT/go"
cp -f "$goroot/LICENSE" "$OUT/go/"
files=$((files + 1))
if [ -f "$goroot/PATENTS" ]; then
  cp -f "$goroot/PATENTS" "$OUT/go/"
  files=$((files + 1))
fi
modules=$((modules + 1))

while IFS='|' read -r path dir; do
  [ "$path" = "$main_path" ] && continue
  if [ -z "$dir" ]; then
    printf 'collect-licenses: %s has no source directory (vendor mode is not supported)\n' "$path" >&2
    exit 1
  fi
  copy_files "$dir" "$OUT/$path" licenses
  if [ "$copied" -eq 0 ]; then
    copy_files "$main_dir/licenses/$path" "$OUT/$path" all
  fi
  if [ "$copied" -eq 0 ]; then
    missing="$missing
$path (at $dir; add licenses/$path/ to the repo or drop the module)"
    continue
  fi
  modules=$((modules + 1))
  files=$((files + copied))
done <<EOF
$deps
EOF

if [ -n "$missing" ]; then
  printf 'collect-licenses: no LICENSE*, LICENCE*, COPYING* or NOTICE* file at the module root of:\n' >&2
  printf '%s\n' "$missing" | sed '/^$/d; s/^/  /' >&2
  exit 1
fi
printf 'collect-licenses: %s modules, %s files under %s\n' "$modules" "$files" "$OUT"
