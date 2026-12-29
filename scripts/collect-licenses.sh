#!/bin/sh
# Synced from cplieger/ci/configs/collect-licenses.sh. Change it there.

# Copy the license texts an image redistributes into its /usr/share/licenses tree.
#   collect-licenses.sh --name IMAGE [--out DIR] [--src DIR] [PACKAGE ...]
#     license and notice files of each folder holding linked Go code or embedded data,
#     and of its parents up to its module root; the Go standard library's under go/
#   collect-licenses.sh --apk ROOT --manifest FILE [--out DIR]
#     every Alpine package under ROOT, run by BusyBox ash (dash cannot parse some APKBUILDs)
#   collect-licenses.sh --source-text [--out DIR]
#     only SOURCE-CODE.txt, which the two modes above also write
# A component with no license text fails the build rather than being skipped, because
# a missing notice is a redistribution breach and the fix is a human decision.
set -eu

OUT=/out/usr/share/licenses
NAME=""
SRC=.
APK=""
MANIFEST=""
go_opts=""
source_only=""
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
    --source-text)
      source_only=1
      shift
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

# One text for every image. It names no version, so no package or image bump changes it.
source_text() {
  mkdir -p "$OUT"
  cat >"$OUT/SOURCE-CODE.txt" <<'EOF'
Source code of the programs in this image

Debian, Ubuntu and Alpine Linux keep the source code of their packages online,
including that of old versions:

  Debian   https://snapshot.debian.org/
  Ubuntu   https://launchpad.net/ubuntu
  Alpine   https://github.com/alpinelinux/aports (the build recipes and patches)
           https://distfiles.alpinelinux.org/distfiles/ (the source archives)

To see which versions this image contains:

  Debian and Ubuntu   dpkg-query -W -f '${source:Package} ${source:Version}\n'
                      In an image without dpkg-query, read the files under
                      /var/lib/dpkg/.
  Alpine              apk list --installed
                      If there is an APK-MANIFEST beside this file, its last
                      column starts with the commit and the path of each
                      package's build recipe. The recipe names the source
                      archives and their original addresses.

The image's repository holds the source code of its own programs. Its README
names the GPL and LGPL programs from elsewhere that were compiled for the image,
and where their source comes from.

For three years after this image was published, cplieger sends a copy of the
source code of the GPL and LGPL programs in it to anyone who asks. To ask, open
an issue in that repository. The image label org.opencontainers.image.source
holds its address.
EOF
}

if [ -n "$source_only" ] && [ -z "$APK$MANIFEST$go_opts" ]; then
  source_text
  exit 0
fi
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
  # Alpine mode: an origin's texts are the license-named files of the archives its
  # APKBUILD names at the aports commit apk recorded (c:), at their paths below builddir's
  # first folder under srcdir, and under spdx/ the SPDX text of each id its packages' L:
  # fields name. An archive comes from Alpine's distfiles mirror, or after a 404 there from
  # its own URL over HTTPS only, and must match the APKBUILD's sha512sums. When neither has
  # it, the last version whose archives can be fetched stands in if its license is the same.
  # An origin with no license file fails when it names no license id, or one with no SPDX text.
  # gitlab.alpinelinux.org answers GitHub-hosted runners 418 (a bot filter); GitHub's
  # mirror of aports serves the same commits at the same paths.
  APORTS=${APK_LICENSES_APORTS:-https://raw.githubusercontent.com/alpinelinux/aports}
  DISTFILES=${APK_LICENSES_DISTFILES:-https://distfiles.alpinelinux.org/distfiles}
  HISTORY=${APK_LICENSES_HISTORY:-https://github.com/alpinelinux/aports/commits}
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

  # read_apkbuild COMMIT: source $d/APKBUILD, that commit's, into files under $d. $built is
  # the version it builds, and $d/license holds its license fields as written, the
  # subpackages' own included; a quoted value can span lines.
  read_apkbuild() {
    rm -f "$d/version"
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
      printf 'collect-licenses: %s: cannot read the APKBUILD at %s:\n' "$origin" "$1" >&2
      sed 's/^/  /' "$d/source.err" >&2
      exit 1
    fi
    built=$(cat "$d/version")
    awk '/(^|[[:space:];])license=/ || more { print; n += gsub(/["\047]/, "&"); more = n % 2 }' \
      "$d/APKBUILD" >"$d/license"
  }

  # Stage the license files of the archives $d/APKBUILD names. When no server has one of
  # them, $lost says which and why, and nothing is staged.
  source_texts() {
    lost=""
    bd=$(cat "$d/builddir")
    bd=${bd%/}
    inside=""
    case "$bd" in "$d/src" | "$d/src/"*) inside=1 ;; esac
    bdrel=${bd#"$d/src"}
    bdrel=${bdrel#/}
    # builddir's first folder under srcdir, not builddir itself, is the path root: icu builds
    # in icu/source while its LICENSE sits in icu/. Another archive's folder keeps its name.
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
          lost="$file: $url answered HTTP 404 and $uri $why"
          rm -rf "${stage:?}/$origin"
          found=0
          return 0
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
      # root (lz4's lib/LICENSE), and REUSE projects keep theirs in LICENSES/. Words may
      # stand before the name when nothing else follows it (Postfix's TLS_LICENSE).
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
        base ~ /^[A-Z0-9._-]+[_-](LICENSE|LICENCE|COPYING)(\.(TXT|MD))?$/ { print path, rel; next }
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
    read_apkbuild "$commit"
    if ! awk -F "$tab" -v b="$built" '$2 == b { f = 1 } END { exit !f }' "$work/members"; then
      printf 'collect-licenses: %s: the APKBUILD at %s builds %s, but %s %s is installed\n' \
        "$origin" "$commit" "$built" "$pkg" "$ver" >&2
      exit 1
    fi

    source_texts
    from=""
    if [ -n "$lost" ]; then
      # Alpine ships a package up to a day before distfiles has its source. Until then the
      # texts are those of the last version whose archives can be fetched, as long as every
      # APKBUILD since then names the same licenses.
      newest=$lost
      cp "$d/license" "$d/license.installed"
      history=$HISTORY/$commit/$repo/$origin/APKBUILD.atom
      but="none of its earlier versions can stand in"
      : >"$d/history"
      fetch "$d/history" "$history" --retry-all-errors 2>/dev/null || but="its history at $history cannot be read"
      sed -n 's|.*<id>[^<]*Commit/\([0-9a-f]\{40\}\)</id>.*|\1|p' "$d/history" >"$d/commits"
      while [ -n "$lost" ] && IFS= read -r at; do
        [ "$at" != "$commit" ] || continue
        fetch "$d/APKBUILD" "$APORTS/$at/$repo/$origin/APKBUILD" 2>/dev/null || break
        read_apkbuild "$at"
        if ! cmp -s "$d/license" "$d/license.installed"; then
          but="its license fields differ from those of $built before it"
          break
        fi
        source_texts
      done <"$d/commits"
      if [ -n "$lost" ]; then
        printf 'collect-licenses: %s: cannot fetch %s, and %s; distfiles adds new sources in its nightly sync, about 01:00 to 02:00 UTC, so re-run the job after it\n' \
          "$origin" "$newest" "$but" >&2
        exit 1
      fi
      from="license texts of $built, aports@$at/$repo/$origin/APKBUILD"
      printf 'collect-licenses: %s: cannot fetch %s; using the %s, which names the same licenses\n' \
        "$origin" "$newest" "$from" >&2
    fi
    printf '%s\t%s\t%s\n' "$origin" "$repo" "$from" >>"$work/repos"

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
  # A row ends with the version its license texts are of, when that is an earlier one.
  awk -F "$tab" 'NR == FNR { repo[$1] = $2; from[$1] = $3; next }
    { print $1, $2, $3, $4, "aports@" $5 "/" repo[$4] "/" $4 "/APKBUILD" (from[$4] == "" ? "" : " (" from[$4] ")") }' \
    "$work/repos" "$work/pkgs" >"$stage/APK-MANIFEST"
  mkdir -p "$OUT"
  cp -Rp "$stage/." "$OUT/"
  source_text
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

# copy_files SRC_DIR DEST_DIR all|licenses: copy the regular files at SRC_DIR's root (all
# of them, or the license and notice names only) into DEST_DIR; sets $copied, $same when an
# earlier copy already holds one of them, and $own to the license texts among them: a
# third-party notice covers copied code, not the folder's, and so does a text with a word
# before its name (ZLIB_LICENSE).
# Two modules can map one path (a parent's sub/LICENSE and module sub's own): the same
# bytes are one text, and two different texts fail the build rather than one replacing
# the other.
copy_files() {
  copied=0
  same=""
  own=0
  for f in "$1"/*; do
    [ -f "$f" ] || continue
    if [ "$3" = licenses ]; then
      case "$(printf '%s' "${f##*/}" | tr '[:lower:]' '[:upper:]')" in
        *.GO) continue ;;
        THIRD_PARTY_NOTICES* | THIRD-PARTY*) ;;
        LICENSE* | LICENCE* | COPYING* | NOTICE*) own=$((own + 1)) ;;
        *[_-]LICENSE | *[_-]LICENSE.TXT | *[_-]LICENSE.MD) ;;
        *[_-]LICENCE | *[_-]LICENCE.TXT | *[_-]LICENCE.MD) ;;
        *[_-]COPYING | *[_-]COPYING.TXT | *[_-]COPYING.MD) ;;
        *) continue ;;
      esac
    fi
    to=$2/${f##*/}
    if [ -e "$to" ]; then
      cmp -s "$f" "$to" && same=1 && continue
      first=$(awk -F "$tab" -v to="$to" '$1 == to { print $2; exit }' "$work/placed")
      printf 'collect-licenses: two texts for %s: %s and %s\n' "${to#"$OUT/"}" \
        "${first:-a text already in $OUT}" "$f" >&2
      exit 1
    fi
    mkdir -p "$2"
    cp -f "$f" "$to"
    printf '%s\t%s\n' "$to" "$f" >>"$work/placed"
    copied=$((copied + 1))
  done
}

main_path=$(go list -m -f '{{.Path}}')
main_dir=$(go list -m -f '{{.Dir}}')
tab=$(printf '\t')
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
: >"$work/placed"

if ! go list -f '{{if eq .Name "main"}}{{.ImportPath}}{{end}}' "$@" >"$work/roots"; then
  printf 'collect-licenses: go list cannot read the packages %s (its error is above)\n' "$*" >&2
  exit 1
fi
roots=$(sed '/^$/d' "$work/roots")
if [ -z "$roots" ]; then
  printf 'collect-licenses: no main package matches: %s\n' "$*" >&2
  exit 1
fi
# A package's own folder and the folder of each file it embeds hold what the binary carries,
# and a license there or in a parent covers it: a ported upstream keeps its LICENSE and
# THIRD_PARTY_NOTICES beside the port, a data set its terms beside the data.
# shellcheck disable=SC2016,SC2086  # $m and $. are Go template variables; import paths carry no whitespace
if ! go list -deps -f '{{if not .Standard}}{{with .Module}}{{$m := .}}{{printf "d\t%s\t%s\t%s\n" $m.Path $m.Dir $.Dir}}{{range $.EmbedFiles}}{{printf "f\t%s\t%s\t%s/%s\n" $m.Path $m.Dir $.Dir .}}{{end}}{{else}}{{printf "m\t%s\n" $.ImportPath}}{{end}}{{end}}' \
  $roots >"$work/packages"; then
  printf 'collect-licenses: go list cannot list what the main packages in %s link (its error is above)\n' "$*" >&2
  exit 1
fi
# One line per folder and each parent up to its module root: module path, module root,
# folder. The main module's root is always among them.
printf '%s\t%s\t%s\n' "$main_path" "$main_dir" "$main_dir" >"$work/folders"
awk -F "$tab" -v OFS="$tab" '
  function refuse(msg) {
    print "collect-licenses: " msg | "cat 1>&2"
    bad = 1
    exit 1
  }
  NF == 0 { next }
  $1 == "m" { refuse($2 " belongs to no module, so its license cannot be found") }
  {
    listed = 1
    d = $4
    if ($1 == "f") sub(/\/[^\/]*$/, "", d)
    if ($3 == "") refuse($2 " has no source directory (vendor mode is not supported)")
    if (d != $3 && index(d, $3 "/") != 1) refuse(d " is outside its module " $2 " at " $3)
    while (1) {
      print $2, $3, d
      if (d == $3) break
      sub(/\/[^\/]*$/, "", d)
    }
  }
  END { if (!bad && !listed) refuse("go list listed no package for " roots) }' roots="$*" \
  "$work/packages" >>"$work/folders" || exit 1
LC_ALL=C sort -u -o "$work/folders" "$work/folders"

if [ ! -f "$main_dir/LICENSE" ]; then
  printf 'collect-licenses: %s has no LICENSE (the main module, at %s)\n' "$main_path" "$main_dir" >&2
  exit 1
fi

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

# A folder's texts land at its path under the module's folder, the image's own for the main
# module. A module's own license is at its root; the repo's licenses/<module path>/ stands in
# for a dependency that ships none.
while IFS="$tab" read -r path dir folder; do
  dest=$OUT/$path
  [ "$path" != "$main_path" ] || dest=$OUT/$NAME
  copy_files "$folder" "$dest${folder#"$dir"}" licenses
  files=$((files + copied))
  [ "$folder" = "$dir" ] || continue
  if [ "$own" -eq 0 ] && [ "$path" != "$main_path" ]; then
    copy_files "$main_dir/licenses/$path" "$OUT/$path" all
    if [ "$copied" -eq 0 ] && [ -z "$same" ]; then
      missing="$missing
$path (at $dir; add licenses/$path/ to the repo or drop the module)"
      continue
    fi
    files=$((files + copied))
  fi
  modules=$((modules + 1))
done <"$work/folders"

if [ -n "$missing" ]; then
  printf 'collect-licenses: no LICENSE*, LICENCE*, COPYING* or NOTICE* file at the module root of:\n' >&2
  printf '%s\n' "$missing" | sed '/^$/d; s/^/  /' >&2
  exit 1
fi
source_text
printf 'collect-licenses: %s modules, %s files under %s\n' "$modules" "$files" "$OUT"
