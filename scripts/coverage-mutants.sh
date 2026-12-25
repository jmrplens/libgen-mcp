#!/usr/bin/env bash
# Run gremlins over one package and make its verdicts mean what they say.
#
# gremlins v0.10.2 does by itself most of what this script used to do for
# v0.6.0. It resolves a `package main` to the directory the mutated file is in,
# where v0.6.0 fell back to the module root and reported every mutant of every
# command under cmd/ LIVED without its tests running, so nothing is staged any
# more. It runs each mutant in the module itself through `go test -overlay`
# rather than in a copy per worker, so a compile done for one is of use to the
# next. And it takes a floor and a ceiling for each mutant's deadline
# (--timeout-min, --timeout-max), with an allowance of its own for the build
# on top, so no coefficient has to be derived from a baseline timed here.
#
# What is left is what it cannot know:
#
#   - PKG names one package, and gremlins walks the whole directory it is
#     given, subpackages included;
#   - a package no test can kill a mutant of, for having no test file under the
#     tags of the run, is refused rather than reported;
#   - a suite that already fails under the command gremlins runs against each
#     mutant is refused, because a failing run is how a mutant is KILLED, and a
#     broken package would score perfectly;
#   - the deadline is bounded on both sides by plain numbers of seconds, and
#     one too short to start `go test` is raised out loud;
#   - an interrupt stops the run and everything under it within seconds.
set -euo pipefail

# The knobs below may carry a decimal point, and awk reads one with the
# locale's separator on some builds. C is the one locale every tool here reads
# the same way.
export LC_ALL=C

# gremlins is installed at this version and nowhere else in the repository.
GREMLINS=github.com/go-gremlins/gremlins/cmd/gremlins@v0.10.2

PKG=${1:?usage: coverage-mutants.sh <package> [budget] [floor] [ceiling]}
BUDGET=${2:-300}
FLOOR=${3:-10}
CEILING=${4:-3600}

# The three knobs are seconds, written as a plain number. awk reads the leading
# digits of anything else and drops the rest, so a ceiling written 2h would be
# read as 2, raised to the floor, and give every mutant about ten seconds, with
# a notice about the floor as the only sign of it.
for knob in "MUTANT_BUDGET=$BUDGET" "MUTANT_BUDGET_FLOOR=$FLOOR" "MUTANT_DEADLINE_MAX=$CEILING"; do
  if ! [[ ${knob#*=} =~ ^[0-9]+([.][0-9]+)?$ ]]; then
    echo "gremlins: ${knob} is not a number of seconds; MUTANT_BUDGET, MUTANT_BUDGET_FLOOR and MUTANT_DEADLINE_MAX (the script's second, third and fourth arguments) are all written as seconds, such as 300 or 3600" >&2
    exit 1
  fi
done

# under reports whether the first number is smaller than the second.
under() {
  awk -v a="$1" -v b="$2" 'BEGIN{exit !(a+0 < b+0)}'
}

# The budget is the least a mutant gets and the ceiling the most, and neither
# may go under the floor: below a few seconds a deadline falls under the fixed
# cost of starting the tests, and every mutant is reported TIMED OUT having
# never run. The floor is applied out loud, or the figure printed below is a
# second lie on top of that.
budget=$BUDGET
if under "$BUDGET" "$FLOOR"; then
  budget=$FLOOR
  echo "gremlins: MUTANT_BUDGET=${BUDGET}s is under the ${FLOOR}s floor and would report untested mutants as timeouts; using ${budget}s"
fi
ceiling=$CEILING
if under "$CEILING" "$FLOOR"; then
  ceiling=$FLOOR
  echo "gremlins: MUTANT_DEADLINE_MAX=${CEILING}s is under the ${FLOOR}s floor and would report untested mutants as timeouts; using ${ceiling}s"
fi
# gremlins refuses a --timeout-max under --timeout-min. The ceiling is the bound
# that keeps a hung mutant from holding a worker, so it is the one that stands.
if under "$ceiling" "$budget"; then
  echo "gremlins: the ${ceiling}s ceiling (MUTANT_DEADLINE_MAX) is under the ${budget}s budget (MUTANT_BUDGET), so each mutant gets ${ceiling}s"
  budget=$ceiling
fi

# GREMLINS_FLAGS is split into words on purpose and then quoted, because its
# documented use carries a regular expression, and a caller passing `.*` to
# --exclude-files would otherwise have it expanded against the working
# directory before gremlins ever saw it.
read -r -a gremlins_flags <<<"${GREMLINS_FLAGS:-}"

# The gate below has to run what gremlins runs, so it has to see what gremlins
# sees: the build tags, a -coverpkg, and whether --integration widens each
# mutant's run to the whole module. Each comes from a flag or from gremlins' own
# environment binding, and a flag wins, so the environment is read first and the
# flags over it in order, the last of a repeated one winning as it does in
# pflag. They are read the way pflag reads them, shorthand clusters such as
# -dte2e included, because a tag that reached gremlins and not the gate is
# exactly how a gate checks nothing. A word this cannot read could be hiding a
# -t, so it is refused rather than guessed at. A setting made only in a
# .gremlins.yaml is out of reach, and the test-file check below stops such a run
# only where it would find no test file at all.
tags=${GREMLINS_UNLEASH_TAGS:-}
coverpkg=${GREMLINS_UNLEASH_COVERPKG:-}
excluded=${GREMLINS_UNLEASH_EXCLUDE_FILES:+yes}
integration=${GREMLINS_UNLEASH_INTEGRATION:-false}
# The deadline flags the caller states, which follow the script's own on the
# command line and so are the ones gremlins uses.
deadline_flags=""
unreadable() {
  echo "gremlins: GREMLINS_FLAGS: cannot read $1 the way gremlins would, so the suite could be checked under other build tags than gremlins runs it under; refusing to measure" >&2
  exit 1
}
i=0
while [ "$i" -lt "${#gremlins_flags[@]}" ]; do
  word=${gremlins_flags[$i]}
  i=$((i + 1))
  case "$word" in
    --)
      break
      ;;
    --*)
      name=${word#--}
      value=""
      inline=""
      case "$name" in
        *=*) value=${name#*=}; name=${name%%=*}; inline=yes ;;
      esac
      # gremlins installs a pflag normalize function (cmd/unleash.go,
      # setFlagsOnCmd) that reads `_` and `.` in a flag name as `-`.
      name=${name//[._]/-}
      # Every flag of `gremlins unleash` that takes a value (cmd/unleash.go,
      # v0.10.2), with the root command's --config and the names it still
      # accepts for a renamed one. The rest are switches.
      case "$name" in
        tags | coverpkg | exclude-files | diff | mutant | workers | test-cpu | config | \
          output | ci-output | output-statuses | output-diff-statuses | \
          coverage-profile | coverage-elapsed | coverage-profile-out | \
          threshold-efficacy | threshold-mutant-coverage | threshold-mcover | threshold-min-mutants | \
          timeout-coefficient | timeout-min | timeout-max | compile-allowance | schemata-build-timeout | \
          test-memory-limit | fail-on | confirm-kills | test-map-dir | test-map-workers | map-workers | \
          cache-dir | cache-salt | cache-env-ignore)
          if [ -z "$inline" ]; then
            [ "$i" -lt "${#gremlins_flags[@]}" ] || unreadable "$word"
            value=${gremlins_flags[$i]}
            i=$((i + 1))
          fi
          ;;
        *)
          [ -n "$inline" ] || value=true
          ;;
      esac
      case "$name" in
        tags) tags=$value ;;
        coverpkg) coverpkg=$value ;;
        integration) integration=$value ;;
        exclude-files) excluded=yes ;;
        timeout-coefficient | timeout-min | timeout-max) deadline_flags="$deadline_flags --$name $value" ;;
      esac
      ;;
    -?*)
      # gremlins' shorthands: d, i, the root command's persistent -s
      # (--silent) and cobra's -h are switches, the rest take a value, written
      # after `=`, joined to the letter, or as the next word.
      cluster=${word#-}
      while [ -n "$cluster" ]; do
        letter=${cluster:0:1}
        cluster=${cluster:1}
        value=true
        case "$letter" in
          d | i | s | h)
            if [ "${#cluster}" -gt 1 ] && [ "${cluster:0:1}" = "=" ]; then
              value=${cluster:1}
              cluster=""
            fi
            ;;
          S | t | D | o | E)
            if [ "${#cluster}" -gt 1 ] && [ "${cluster:0:1}" = "=" ]; then
              value=${cluster:1}
            elif [ -n "$cluster" ]; then
              value=$cluster
            elif [ "$i" -lt "${#gremlins_flags[@]}" ]; then
              value=${gremlins_flags[$i]}
              i=$((i + 1))
            else
              unreadable "$word"
            fi
            cluster=""
            ;;
          *)
            unreadable "$word"
            ;;
        esac
        case "$letter" in
          t) tags=$value ;;
          i) integration=$value ;;
          E) excluded=yes ;;
        esac
      done
      ;;
  esac
done
# The spellings of true strconv.ParseBool takes, which is what decides both the
# flag and gremlins' reading of its variable.
case "$integration" in
  1 | t | T | TRUE | true | True) integration=yes ;;
  *) integration="" ;;
esac
tag_args=()
[ -z "$tags" ] || tag_args=(-tags "$tags")

root=$(go list -m -f '{{.Dir}}')
# go list prints native paths, which carry backslashes on Windows. The package
# directory is cut against the root and written into a pattern, and a strip that
# expects a slash strips nothing on a backslash, so both are written with
# slashes once, which go and Git Bash both read on every platform.
root=${root//\\//}

# covered_by_coverpkg reports whether the -coverpkg patterns name the package
# whose import path it is given: 0 when they do, 1 when they resolve and miss
# it, and 2 when go list could not resolve them at all (an empty entry in the
# list, or one go reads as a flag), which is not the same answer and is not
# reported as one. They are resolved the way gremlins' coverage run resolves
# them: a comma-separated list, from the module root, under the same tags. A
# pattern that matches nothing lists nothing, which is a no.
covered_by_coverpkg() {
  local patterns listed
  IFS=, read -r -a patterns <<<"$coverpkg"
  listed=$(cd "$root" && go list -e ${tag_args[@]+"${tag_args[@]}"} -f '{{.ImportPath}}' "${patterns[@]}") || return 2
  grep -qxF -- "$1" <<<"$listed"
}

# PKG names one package. A pattern matching several (./internal/...) would be
# listed as several records below and read as one, so the refusal that came
# out of it described a package that does not exist. It is refused here, by
# name, before anything else is read from the listing.
matched=$(go list -e ${tag_args[@]+"${tag_args[@]}"} -f '{{.Dir}}' "$PKG" | awk 'END{print NR}')
if [ "$matched" -gt 1 ]; then
  echo "gremlins: $PKG matches $matched packages, and this recipe measures one package at a time; name one, such as PKG=./internal/netguard, and run it once per package" >&2
  exit 1
fi

# The package is loaded under those tags, and -e keeps one go cannot load
# (every file behind a tag nobody passed, a path that is not there) from ending
# the script with go's own message, which does not say what to do about it.
#
# A package with no test file under its tags is refused unless the run is an
# integration run with a -coverpkg that names the package, and the package is
# one another package's test can link. Each mutant runs only this package's
# tests unless --integration is given, so without it no mutant of such a
# package can be killed, and unless a -coverpkg names it nothing covers its
# blocks and every mutant is reported NOT COVERED: a -coverpkg naming only
# other packages leaves it exactly as uncovered as none. Under both, the
# module's other tests cover its blocks and gremlins runs them against each
# mutant, so it is measured, and the run says so. No other package's test can
# link a package main, so one without tests is refused whatever -i and
# -coverpkg say.
listing=$(go list -e ${tag_args[@]+"${tag_args[@]}"} -f '{{.Name}}
{{.Dir}}
{{.ImportPath}}
{{len .TestGoFiles}} {{len .XTestGoFiles}}
{{with .Error}}{{.}}{{end}}' "$PKG")
{
  IFS= read -r pkgname
  IFS= read -r pkgdir
  IFS= read -r pkgpath
  read -r tests xtests
  listerr=$(cat)
} <<<"$listing"
pkgdir=${pkgdir//\\//}
refusal=""
# Whether the refusal may suggest measuring through the module's other tests,
# which is no suggestion for a package they cannot link.
elsewhere=1
if [ -n "$listerr" ]; then
  refusal="go cannot load $PKG under build tags ${tags:-(none)}: $listerr"
elif [ "$tests $xtests" = "0 0" ]; then
  covered=1
  if [ "$pkgname" = main ]; then
    elsewhere=""
    refusal="$PKG has no test files under build tags ${tags:-(none)}, and it is a package main, which no other package's test can link, so no -coverpkg covers it and every mutant would be reported NOT COVERED; refusing to measure"
  elif [ -z "$integration" ] || [ -z "$coverpkg" ]; then
    refusal="$PKG has no test files under build tags ${tags:-(none)}, so no mutant of it could be killed: each mutant runs only this package's tests without --integration, and without a -coverpkg every one is reported NOT COVERED; refusing to measure"
  elif covered_by_coverpkg "$pkgpath"; then
    covered=0
  else
    covered=$?
  fi
  if [ -z "$refusal" ] && [ "$covered" = 2 ]; then
    refusal="go list could not resolve -coverpkg $coverpkg (its own message is above); refusing to measure"
  elif [ -z "$refusal" ] && [ "$covered" = 1 ]; then
    refusal="$PKG has no test files under build tags ${tags:-(none)}, and -coverpkg $coverpkg does not name $pkgpath, so nothing would cover its blocks and every mutant would be reported NOT COVERED; refusing to measure"
  elif [ -z "$refusal" ]; then
    echo "gremlins: $PKG has no test files under build tags ${tags:-(none)}; measuring it through the module's other tests, which --integration runs against each mutant and -coverpkg $coverpkg lets cover it"
  fi
fi
if [ -n "$refusal" ]; then
  echo "gremlins: $refusal" >&2
  hint="gremlins: a package behind a build tag is measured with GREMLINS_FLAGS='--tags <tag>', which reaches this check and gremlins alike; a tag set only in a .gremlins.yaml reaches gremlins and not the check."
  if [ -n "$elsewhere" ]; then
    hint="$hint One tested only from elsewhere in the module is measured with GREMLINS_FLAGS='-i --coverpkg <pattern>', a pattern that names it"
  fi
  echo "$hint" >&2
  exit 1
fi

# The two temporary paths are removed whatever happens, and an interrupt ends
# the run rather than returning to it: a cleanup that is also the handler for
# INT and TERM returns to the script, so a signal during the gate would go on
# to start gremlins, and one during gremlins would let the run exit 0. Exiting
# from the handler runs the EXIT trap, which cleans up.
#
# The handler also has to run when the signal arrives, not hours later. bash
# runs no trap while it waits for a foreground child, so both long children,
# the gate and gremlins, are started in the background, in a process group of
# their own where setsid exists, and waited for with `wait`, which a trapped
# signal interrupts at once. The handler then stops the group, TERM first.
#
# gremlins puts each go test in a process group of its own, out of reach of a
# signal sent to this one, and stops them itself when it is told to end. So it
# is given five seconds to do that before it is killed, half of the ten
# `docker stop` allows: killed at once it would leave its go tests running with
# nobody to end them. It is a binary built into a temporary directory
# beforehand, so the process signalled is gremlins and not a `go run` wrapper
# that dies without passing the signal on.
out=""
tooldir=""
child=""
own_group=""
if command -v setsid >/dev/null 2>&1; then
  own_group=yes
fi
cleanup() {
  if [ -n "$tooldir" ] && [ -d "$tooldir" ]; then
    rm -rf "$tooldir"
  fi
  if [ -n "$out" ]; then
    rm -f "$out"
  fi
}
# run_in runs a command in the directory it is given, in the background and in
# a process group of its own where setsid exists, and returns its status. The
# subshell execs setsid, which as a background job's process is not a group
# leader and so execs the command in place: $! is the command, and its process
# group.
run_in() {
  local dir=$1 status=0
  shift
  if [ -n "$own_group" ]; then
    (cd "$dir" && exec setsid "$@") &
  else
    (cd "$dir" && exec "$@") &
  fi
  child=$!
  wait "$child" || status=$?
  child=""
  return "$status"
}
# stop_child ends the running child and everything in its group: TERM, up to
# five seconds for it to go, then KILL, then a wait to reap it.
stop_child() {
  local target i=0
  [ -n "$child" ] || return 0
  target=$child
  [ -z "$own_group" ] || target="-$child"
  kill -TERM -- "$target" 2>/dev/null || true
  while kill -0 -- "$target" 2>/dev/null && [ "$i" -lt 50 ]; do
    sleep 0.1
    i=$((i + 1))
  done
  kill -KILL -- "$target" 2>/dev/null || true
  wait "$child" 2>/dev/null || true
  child=""
}
on_signal() {
  stop_child
  exit "$1"
}
trap cleanup EXIT
trap 'on_signal 130' INT
trap 'on_signal 143' TERM

# What gremlins runs against each mutant, named from the module root: the
# package itself, since the default exclusion keeps every mutant in it, or its
# whole subtree when the caller's own exclusion may leave packages below it to
# be mutated, each run as its own package, or the whole module under
# --integration.
if [ -n "$integration" ]; then
  each=./...
elif [ "$pkgdir" = "$root" ]; then
  each=.
  [ -z "$excluded" ] || each=./...
else
  each="./${pkgdir#"$root"/}"
  [ -z "$excluded" ] || each="$each/..."
fi

out=$(mktemp)
tooldir=$(mktemp -d)
(cd "$root" && go mod download)
GOBIN="$tooldir" go install "$GREMLINS"

# The command gremlins runs against each mutant, run once against the unmutated
# package (getTestArgs in internal/engine/executor.go, v0.10.2, which adds the
# overlay carrying the mutant and a -timeout). gremlins reads a failing run of
# it as a killed mutant and gates only on its own coverage run, which is not the
# same command: a test that behaves differently when coverage is on passes that
# one and fails this, and every mutant of it would then read as killed.
if ! run_in "$root" go test -count=1 -vet=off ${tag_args[@]+"${tag_args[@]}"} -failfast "$each" >"$out" 2>&1; then
  cat "$out" >&2
  echo "gremlins: $PKG does not pass its own tests, or another package of the run does not (the output above says which), so every mutant would read as killed; refusing to measure" >&2
  echo "gremlins: the command that failed is go test -vet=off${tags:+ -tags $tags} -failfast $each, run from the module root" >&2
  exit 1
fi

# gremlins gives each mutant a multiple of what its tests took in the coverage
# run, never under --timeout-min and never over --timeout-max, and the build is
# paid for out of its own allowance (--compile-allowance, two minutes) rather
# than out of this. The multiple is 8 rather than gremlins' 5, so a package
# slower than the budget still gets a real margin over its own runtime while
# four workers share the machine.
echo "gremlins: each mutant of $PKG may run for 8 times what its tests take, at least ${budget}s and at most ${ceiling}s, and its build is not counted"
if [ -n "$deadline_flags" ]; then
  echo "gremlins: GREMLINS_FLAGS states${deadline_flags}, which gremlins uses in place of the figure above"
fi

# PKG names ONE package, which is what the target's usage line says. gremlins
# does not read it that way: it walks the directory it is given, so a package
# with anything under it is measured together with its whole subtree.
#
# --exclude-files takes a regexp over the path RELATIVE TO THE TARGET, so a
# path with a separator in it is exactly a file below the package, and `/`
# excludes all of them and nothing else. A leaf package has none, so passing it
# there changes no figure.
#
# A caller who states their own exclusion, as a flag in any spelling or through
# GREMLINS_UNLEASH_EXCLUDE_FILES, is left alone: they are asking for a
# different measurement, and two rules for one flag is how one of them silently
# wins. A flag passed here would override their variable without a word. It goes
# before the caller's words, so a `--` among them cannot turn it into a target.
default_exclusion=()
if [ -z "$excluded" ]; then
  default_exclusion=(--exclude-files=/)
fi

run_in "$PWD" "$tooldir/gremlins" unleash --workers 4 \
  --timeout-coefficient 8 "--timeout-min=${budget}s" "--timeout-max=${ceiling}s" \
  ${default_exclusion[@]+"${default_exclusion[@]}"} ${gremlins_flags[@]+"${gremlins_flags[@]}"} "$PKG"
