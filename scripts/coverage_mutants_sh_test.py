#!/usr/bin/env python3
"""Tests scripts/coverage-mutants.sh, the recipe behind `make coverage-mutants`.

The script decides what gremlins cannot: that PKG is one package rather than a
subtree, that some test could kill a mutant of it, that its suite passes under
the very command gremlins runs against each mutant (a failing one reads as a
kill), and between which two figures each mutant's deadline falls.

It used to decide two things more, which gremlins v0.10.2 decides itself. A
`package main` was measured through a staged copy, since v0.6.0 ran the module
root's tests for one, and the per-mutant deadline was a coefficient derived
from a baseline timed here, since v0.6.0 had no floor under it. The cases that
held those two are gone with them, and what stands in their place is that a
`package main` is handed to gremlins where it is, and that the knobs reach
gremlins as the bounds it now takes.

These cases drive the real script against a stand-in `go` placed first on
PATH, which answers the `go list`, `go mod download`, `go install` and
`go test` calls from what each case configures, records every call, and records
the gremlins run instead of starting it. What is asserted is what reaches
gremlins and the gate before it, and the refusals that stop a run whose figures
would mean nothing.

Run with:

    python3 -m unittest discover -s scripts -p 'coverage_mutants_sh_test.py'
"""

import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest

ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
SCRIPT = os.path.join(ROOT, "scripts", "coverage-mutants.sh")
GREMLINS = "github.com/go-gremlins/gremlins/cmd/gremlins@v0.10.2"

# The script's own defaults. `make coverage-mutants` always passes all three,
# as MUTANT_BUDGET, MUTANT_BUDGET_FLOOR and MUTANT_DEADLINE_MAX, so the
# Makefile's are the ones a run gets, and
# test_makefile_passes_the_scripts_defaults holds the two sets together.
DEFAULT_BUDGET = 300
DEFAULT_FLOOR = 10
DEFAULT_CEILING = 3600

# Stands in for the go command. Configured through STUB_* variables, which
# the script passes through untouched, and appends one JSON line per call to
# STUB_LOG. Its interpreter line is written in setUp, naming the interpreter
# running these tests with -S: an `env python3` can land on a version manager's
# shim, and site initialisation can import whatever .pth files an environment
# carries, each costing most of a second that every go call would then pay.
# The stand-in needs the standard library only.
STUB_GO = r'''import json
import os
import signal
import sys
import time

args = sys.argv[1:]
env = os.environ


def tags_of(argv):
    tags = []
    for i, arg in enumerate(argv):
        if arg == "-tags" and i + 1 < len(argv):
            tags = argv[i + 1].split(",")
        elif arg.startswith("-tags="):
            tags = arg[len("-tags="):].split(",")
    return tags


def tagged(argv):
    need = env.get("STUB_NEEDS_TAG", "")
    return not need or need in tags_of(argv)


def render(template, fields):
    for placeholder, value in fields.items():
        template = template.replace(placeholder, value)
    if "{{" in template:
        sys.stderr.write("stub go list cannot render " + template + "\n")
        sys.exit(2)
    return template


def import_path(directory):
    below = os.path.relpath(directory, env["STUB_ROOT"])
    return "example.com/m" if below == "." else "example.com/m/" + below.replace(os.sep, "/")


def package_dirs(pattern):
    """The package directories a pattern names, as go list resolves it from
    the working directory: a directory, or one ending in /... that takes
    every package below it. A pattern matching nothing names nothing."""
    recursive = pattern.endswith("/...")
    base = os.path.normpath(os.path.join(os.getcwd(), pattern[:-4] if recursive else pattern))
    found = []
    for directory, _, files in os.walk(base):
        if any(name.endswith(".go") for name in files):
            found.append(directory)
        if not recursive:
            break
    return found


def import_paths(pattern):
    return [import_path(directory) for directory in package_dirs(pattern)]


def started():
    """Marks the long child as running, with its pid, and makes it ignore
    SIGTERM when the case asks for a child that outlives the signal, or take
    the seconds the case gives it to end when it is told to."""
    if env.get("STUB_IGNORE_TERM"):
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
    elif env.get("STUB_TERM_TAKES"):
        def leave(signum, frame):
            time.sleep(float(env["STUB_TERM_TAKES"]))
            with open(env["STUB_STARTED"] + ".left", "w", encoding="utf-8") as fh:
                fh.write("left")
            sys.exit(130)
        signal.signal(signal.SIGTERM, leave)
    with open(env["STUB_STARTED"], "w", encoding="utf-8") as fh:
        fh.write(str(os.getpid()))


entry = {"argv": args, "cwd": os.getcwd(), "goflags": env.get("GOFLAGS")}
try:
    entry["stdout"] = os.readlink("/proc/self/fd/1")
except OSError:
    entry["stdout"] = None

status = 0
if args[:2] == ["list", "-m"]:
    print(render(args[args.index("-f") + 1], {"{{.Dir}}": env["STUB_ROOT"]}))
elif args[:1] == ["list"] and args[args.index("-f") + 1] == "{{.ImportPath}}":
    # The -coverpkg resolution: every pattern after the template. An empty
    # one is refused the way go refuses it, with a status and no listing.
    patterns = args[args.index("-f") + 2:]
    if "" in patterns:
        sys.stderr.write('go: invalid package: ""\n')
        status = 1
    else:
        for pattern in patterns:
            for listed in import_paths(pattern):
                print(listed)
elif args[:1] == ["list"] and args[args.index("-f") + 1] == "{{.Dir}}":
    # How many packages PKG matches: one directory per line.
    for directory in package_dirs(args[-1]):
        print(directory)
elif args[:1] == ["install"]:
    # gremlins built into GOBIN: a wrapper that comes back here as `run`, so
    # every case reads gremlins' own arguments the same way. It execs, so the
    # process the script signals is this stand-in.
    entry["gobin"] = env.get("GOBIN")
    wrapper = os.path.join(env["GOBIN"], "gremlins")
    with open(wrapper, "w", encoding="utf-8") as fh:
        fh.write('#!/bin/sh\nexec "%s" run "$@"\n' % os.path.abspath(sys.argv[0]))
    os.chmod(wrapper, 0o755)
elif args[:1] == ["list"]:
    pkgdir = os.path.normpath(os.path.join(os.getcwd(), args[-1]))
    name = env.get("STUB_PKG_NAME") or os.path.basename(pkgdir)
    shown = pkgdir
    separator = env.get("STUB_DIR_SEPARATOR")
    if separator and pkgdir != env["STUB_ROOT"]:
        # The part below the module root as Windows prints it: the root is
        # left as it is, since the script changes into it.
        below = os.path.relpath(pkgdir, env["STUB_ROOT"])
        shown = env["STUB_ROOT"] + separator + below.replace("/", separator)
    counts = env.get("STUB_TEST_FILES", "3 0") if tagged(args) else "0 0"
    error = ""
    if not tagged(args) and env.get("STUB_ALL_TAGGED"):
        name = ""
        error = "package example.com/m/%s: build constraints exclude all Go files in %s" % (
            os.path.basename(pkgdir), pkgdir)
    if error and "-e" not in args:
        sys.stderr.write(error + "\n")
        status = 1
    else:
        tests, xtests = counts.split()
        print(render(args[args.index("-f") + 1], {
            "{{.Name}}": name,
            "{{.Dir}}": shown,
            "{{.ImportPath}}": import_path(pkgdir),
            "{{len .TestGoFiles}}": tests,
            "{{len .XTestGoFiles}}": xtests,
            "{{with .Error}}{{.}}{{end}}": error,
        }))
elif args[:2] == ["mod", "download"]:
    pass
elif args[:1] == ["test"]:
    pattern = args[-1]
    entry["pattern_dir_exists"] = os.path.isdir(os.path.join(os.getcwd(), pattern.rstrip(".").rstrip("/")))
    if not tagged(args):
        print("?   \t%s\t[no test files]" % pattern)
    else:
        if env.get("STUB_STARTED_ON") == "test":
            started()
        time.sleep(float(env.get("STUB_TEST_SLEEP", "0")))
        if env.get("STUB_TEST_FAIL"):
            print("--- FAIL: TestPlanted (0.00s)")
            print("FAIL\t%s\t0.100s" % pattern)
            status = 1
        else:
            print("ok  \t%s\t0.912s" % pattern)
elif args[:1] == ["run"]:
    entry["target_exists"] = os.path.isdir(os.path.join(os.getcwd(), args[-1]))
    if env.get("STUB_STARTED_ON") == "run":
        started()
    time.sleep(float(env.get("STUB_GREMLINS_SLEEP", "0")))
    status = int(env.get("STUB_GREMLINS_STATUS", "0"))
else:
    sys.stderr.write("stub go: unexpected call %r\n" % (args,))
    status = 2

entry["status"] = status
with open(env["STUB_LOG"], "a", encoding="utf-8") as fh:
    fh.write(json.dumps(entry) + "\n")
sys.exit(status)
'''


class CoverageMutantsTest(unittest.TestCase):

    def setUp(self):
        self.scratch = tempfile.mkdtemp(prefix="coverage-mutants-")
        self.addCleanup(shutil.rmtree, self.scratch, True)
        self.root = os.path.join(self.scratch, "module")
        for pkg, clause in (("internal/pkg", "pkg"), ("cmd/tool", "main")):
            os.makedirs(os.path.join(self.root, pkg))
            with open(os.path.join(self.root, pkg, "doc.go"), "w", encoding="utf-8") as fh:
                fh.write("package %s\n" % clause)
        with open(os.path.join(self.root, "go.mod"), "w", encoding="utf-8") as fh:
            fh.write("module example.com/m\n\ngo 1.27\n")
        self.bin = os.path.join(self.scratch, "bin")
        os.makedirs(self.bin)
        stub = os.path.join(self.bin, "go")
        with open(stub, "w", encoding="utf-8") as fh:
            fh.write("#!" + sys.executable + " -S\n" + STUB_GO)
        os.chmod(stub, 0o755)
        self.log = os.path.join(self.scratch, "go.log")
        self.tmp = os.path.join(self.scratch, "tmp")
        os.makedirs(self.tmp)

    def environment(self, env):
        run_env = {k: v for k, v in os.environ.items()
                   if not k.startswith("GREMLINS_") and k != "GOFLAGS" and not k.startswith("STUB_")}
        run_env.update({
            "PATH": self.bin + os.pathsep + os.environ.get("PATH", ""),
            "TMPDIR": self.tmp,
            "STUB_LOG": self.log,
            "STUB_ROOT": self.root,
        })
        run_env.update(env)
        return run_env

    def calls(self):
        with open(self.log, encoding="utf-8") as fh:
            return [json.loads(line) for line in fh]

    def run_script(self, *args, flags="", env=None):
        """Runs the script from the module root, the way make does, and
        returns the finished process with the go calls it made."""
        open(self.log, "w", encoding="utf-8").close()
        proc = subprocess.run([SCRIPT, *args], cwd=self.root,
                              env=self.environment(dict({"GREMLINS_FLAGS": flags}, **(env or {}))),
                              capture_output=True, text=True, timeout=120, check=False)
        self.assertEqual(os.listdir(self.tmp), [], "a temporary file was left behind")
        return proc, self.calls()

    def start_script(self, pkg, env):
        """Starts the script and returns it with the pid of its long child,
        once that child is running."""
        open(self.log, "w", encoding="utf-8").close()
        started = os.path.join(self.scratch, "started")
        for leftover in (started, started + ".left"):
            if os.path.exists(leftover):
                os.remove(leftover)
        proc = subprocess.Popen([SCRIPT, pkg], cwd=self.root,
                                env=self.environment(dict(env, STUB_STARTED=started)),
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            if os.path.exists(started) and os.path.getsize(started) > 0:
                break
            time.sleep(0.02)
        self.assertTrue(os.path.exists(started), "the stand-in was never reached")
        with open(started, encoding="utf-8") as fh:
            return proc, int(fh.read())

    @staticmethod
    def of(calls, *prefix):
        return [c for c in calls if c["argv"][:len(prefix)] == list(prefix)]

    @staticmethod
    def package_lists(calls):
        return [c for c in calls if c["argv"][:1] == ["list"] and c["argv"][1:2] != ["-m"]]

    @staticmethod
    def tags_of(argv):
        tags = None
        for i, arg in enumerate(argv):
            if arg == "-tags" and i + 1 < len(argv):
                tags = argv[i + 1]
        return tags

    def gremlins(self, proc, calls):
        """The words gremlins was given, after the stand-in's own `run`."""
        runs = self.of(calls, "run")
        self.assertEqual(len(runs), 1, proc.stdout + proc.stderr)
        self.assertTrue(runs[0]["target_exists"], runs[0]["argv"])
        return runs[0]["argv"][1:]

    def assert_refused_before_gremlins(self, proc, calls):
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertEqual(self.of(calls, "run"), [], "gremlins was started")

    @staticmethod
    def own_words(budget, ceiling):
        """What the script passes gremlins before the caller's words."""
        return ["unleash", "--workers", "4", "--timeout-coefficient", "8",
                "--timeout-min=%ss" % budget, "--timeout-max=%ss" % ceiling]

    def test_the_knobs_reach_gremlins_as_the_bounds_of_each_mutants_deadline(self):
        # gremlins reads a duration with its unit, so a bare number of seconds
        # would be refused, and it refuses a ceiling under the floor it is
        # given, so a ceiling under the budget has to bring the budget down.
        cases = [
            ("the defaults", (), str(DEFAULT_BUDGET), str(DEFAULT_CEILING), []),
            ("the ceiling defaults to an hour", ("30", "10"), "30", str(DEFAULT_CEILING), []),
            ("all three", ("30", "10", "600"), "30", "600", []),
            ("a fraction of a second", ("0.5", "0.25", "2.5"), "0.5", "2.5", []),
            ("a budget under the floor", ("2", "10"), "10", str(DEFAULT_CEILING),
             ["MUTANT_BUDGET=2s is under the 10s floor"]),
            ("a ceiling under the floor", ("30", "10", "5"), "10", "10",
             ["MUTANT_DEADLINE_MAX=5s is under the 10s floor", "10s ceiling (MUTANT_DEADLINE_MAX) is under the 30s budget"]),
            ("a ceiling under the budget", ("300", "10", "60"), "60", "60",
             ["60s ceiling (MUTANT_DEADLINE_MAX) is under the 300s budget"]),
        ]
        notices = ("MUTANT_BUDGET=", "MUTANT_DEADLINE_MAX=", "ceiling (MUTANT_DEADLINE_MAX) is under")
        for name, knobs, budget, ceiling, says in cases:
            with self.subTest(name):
                proc, calls = self.run_script("./internal/pkg", *knobs)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertEqual(self.gremlins(proc, calls),
                                 self.own_words(budget, ceiling) + ["--exclude-files=/", "./internal/pkg"])
                self.assertIn("at least %ss and at most %ss" % (budget, ceiling), proc.stdout)
                for notice in says:
                    self.assertIn(notice, proc.stdout)
                self.assertEqual(sum(proc.stdout.count(n) for n in notices), len(says), proc.stdout)

    def test_a_deadline_flag_of_the_callers_comes_last_and_is_announced(self):
        # pflag takes the last of a repeated flag, so the caller's has to
        # follow the script's, and a run that did not say so would print a
        # deadline that is not in force.
        cases = [
            ("--timeout-coefficient 20", "--timeout-coefficient 20"),
            ("--timeout_min=5m", "--timeout-min 5m"),
            ("--timeout-max 1h --workers 2", "--timeout-max 1h"),
            ("--timeout-min 5s --timeout-max 9s", "--timeout-min 5s --timeout-max 9s"),
        ]
        for flags, says in cases:
            with self.subTest(flags=flags):
                proc, calls = self.run_script("./internal/pkg", flags=flags)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertEqual(self.gremlins(proc, calls),
                                 self.own_words(DEFAULT_BUDGET, DEFAULT_CEILING) + ["--exclude-files=/"]
                                 + flags.split() + ["./internal/pkg"])
                self.assertIn("GREMLINS_FLAGS states %s, which gremlins uses" % says, proc.stdout)
        with self.subTest("nothing is announced for a caller who states none"):
            proc, _ = self.run_script("./internal/pkg", flags="--workers 2")
            self.assertNotIn("GREMLINS_FLAGS states", proc.stdout)

    def test_knobs_that_are_not_seconds_are_refused(self):
        # awk reads the leading digits of anything and drops the rest, so a
        # ceiling written 2h would have been read as 2 and raised to the
        # floor, handing every mutant about ten seconds.
        cases = [
            (("./internal/pkg", "30", "10", "2h"), "MUTANT_DEADLINE_MAX=2h"),
            (("./internal/pkg", "5m"), "MUTANT_BUDGET=5m"),
            (("./internal/pkg", "30", "ten"), "MUTANT_BUDGET_FLOOR=ten"),
            (("./internal/pkg", "30", "10", "-1"), "MUTANT_DEADLINE_MAX=-1"),
            (("./internal/pkg", "30", "10", "1e9"), "MUTANT_DEADLINE_MAX=1e9"),
        ]
        for args, says in cases:
            with self.subTest(args=args):
                proc, calls = self.run_script(*args)
                self.assert_refused_before_gremlins(proc, calls)
                self.assertEqual(calls, [], "a go command ran before the knobs were read")
                self.assertIn(says + " is not a number of seconds", proc.stderr)

    def test_makefile_passes_the_scripts_defaults(self):
        # make always passes the three knobs, so the script's own defaults
        # never apply through it, and the two sets have to say the same.
        with open(os.path.join(ROOT, "Makefile"), encoding="utf-8") as fh:
            makefile = fh.read()
        for name, want in (("MUTANT_BUDGET", DEFAULT_BUDGET), ("MUTANT_BUDGET_FLOOR", DEFAULT_FLOOR),
                           ("MUTANT_DEADLINE_MAX", DEFAULT_CEILING)):
            with self.subTest(name):
                match = re.search(r"^%s \?= (\S+)$" % name, makefile, re.MULTILINE)
                self.assertIsNotNone(match, "no `%s ?=` default in the Makefile" % name)
                self.assertEqual(match.group(1), str(want))
        with self.subTest("the recipe passes all four, in order"):
            self.assertRegex(
                makefile,
                r"(?m)^\t@scripts/coverage-mutants\.sh \$\(PKG\) \$\(MUTANT_BUDGET\) "
                r"\$\(MUTANT_BUDGET_FLOOR\) \$\(MUTANT_DEADLINE_MAX\)$")
        with self.subTest("gremlins is pinned in the script and nowhere in the Makefile"):
            self.assertNotIn("go-gremlins/gremlins", makefile)
            with open(SCRIPT, encoding="utf-8") as fh:
                self.assertIn(GREMLINS, fh.read())

    def test_build_tags_given_to_gremlins_reach_every_go_command_before_it(self):
        # Every spelling pflag reads a value for -t/--tags in, including a
        # shorthand cluster behind a boolean one, and gremlins' own
        # environment binding, which a flag overrides.
        cases = [
            ("--tags e2e", {}),
            ("--tags=e2e", {}),
            ("-t e2e", {}),
            ("-t=e2e", {}),
            ("-te2e", {}),
            ("-dt e2e", {}),
            ("-dte2e", {}),
            ("-dt=e2e", {}),
            ("--tags other --tags e2e", {}),
            ("", {"GREMLINS_UNLEASH_TAGS": "e2e"}),
            ("--tags e2e", {"GREMLINS_UNLEASH_TAGS": "other"}),
            # pflag stops at `--`, so what follows it is no flag of gremlins'
            # and must not reach the gate as one.
            ("--tags e2e -- -tother", {}),
        ]
        for flags, env in cases:
            with self.subTest(flags=flags, env=env):
                # Every file behind the tag but one, so an untagged run finds
                # no tests.
                proc, calls = self.run_script("./internal/pkg", flags=flags, env=dict(env, STUB_NEEDS_TAG="e2e"))
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                lists = self.package_lists(calls)
                self.assertTrue(lists)
                gates = self.of(calls, "test")
                self.assertEqual(len(gates), 1)
                for call in lists + gates:
                    self.assertEqual(self.tags_of(call["argv"]), "e2e", call["argv"])

    def test_a_flag_that_takes_a_value_does_not_leave_it_to_be_read_as_a_flag(self):
        # The value of a flag this reading took for a switch would be read as
        # the next word, so `--cache-salt -t` would set a build tag. Each flag
        # that takes a value in v0.10.2 is given one that would do that.
        with open(SCRIPT, encoding="utf-8") as fh:
            listed = re.search(r"case \"\$name\" in\n\s+(tags \| .*?)\)\n", fh.read(), re.DOTALL)
        self.assertIsNotNone(listed, "the script's list of value-taking flags was not found")
        names = [n for n in re.split(r"[\s|\\]+", listed.group(1)) if n]
        self.assertIn("compile-allowance", names)
        for name in names:
            if name in ("tags", "coverpkg", "exclude-files"):
                continue
            with self.subTest(name):
                proc, calls = self.run_script("./internal/pkg", flags="--%s -tother" % name)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertIsNone(self.tags_of(self.of(calls, "test")[0]["argv"]))

    def test_package_with_no_test_files_under_its_tags_is_refused(self):
        cases = [
            # Tests exist only behind a tag nobody passed.
            ("tagged tests, untagged run", "", {"STUB_NEEDS_TAG": "e2e"}, "no test files"),
            # No tests at all: internal/version's shape.
            ("no tests", "", {"STUB_TEST_FILES": "0 0"}, "no test files"),
            # One of the two that would let tests elsewhere measure it is not
            # enough: without --integration each mutant runs only this
            # package's tests, and without -coverpkg nothing covers it.
            ("no tests, integration alone", "-i", {"STUB_TEST_FILES": "0 0"}, "no test files"),
            ("no tests, -coverpkg alone", "--coverpkg ./...", {"STUB_TEST_FILES": "0 0"}, "no test files"),
            # Every file behind the tag: go list itself reports the package
            # unloadable, which must reach the reader as the same refusal.
            ("every file tagged", "", {"STUB_NEEDS_TAG": "e2e", "STUB_ALL_TAGGED": "1"},
             "build constraints exclude all Go files"),
        ]
        for name, flags, env, says in cases:
            with self.subTest(name):
                proc, calls = self.run_script("./internal/pkg", flags=flags, env=env)
                self.assert_refused_before_gremlins(proc, calls)
                self.assertEqual(self.of(calls, "test"), [])
                self.assertIn(says, proc.stderr)
                self.assertIn("GREMLINS_FLAGS='--tags", proc.stderr)
                self.assertIn("GREMLINS_FLAGS='-i --coverpkg", proc.stderr)
                self.assertIn("build tags (none)", proc.stderr)

    def test_package_whose_tests_are_elsewhere_is_measured_under_integration_and_coverpkg(self):
        # Under both, the module's other tests cover the package's blocks and
        # gremlins runs them against each mutant, so a mutant can be killed
        # and the run is measured rather than refused. The -coverpkg names the
        # package in each spelling go test reads one in: a pattern enclosing
        # it, the package itself, and a comma-separated list whose second
        # entry is the one naming it.
        for flags in ("-i --coverpkg ./...", "--integration --coverpkg=./internal/...",
                      "-i --coverpkg ./internal/pkg", "-i --coverpkg ./cmd/...,./internal/pkg"):
            with self.subTest(flags=flags):
                proc, calls = self.run_script("./internal/pkg", flags=flags, env={"STUB_TEST_FILES": "0 0"})
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertNotIn("refusing", proc.stderr)
                self.assertIn("measuring it through the module's other tests", proc.stdout)
                self.gremlins(proc, calls)
                self.assertEqual([c["argv"][-1] for c in self.of(calls, "test")], ["./..."])
        with self.subTest("the pattern is resolved from the root under the tags gremlins is given"):
            proc, calls = self.run_script("./internal/pkg", flags="--tags e2e -i --coverpkg ./internal/...",
                                          env={"STUB_TEST_FILES": "0 0"})
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            resolutions = [c for c in self.package_lists(calls) if "{{.ImportPath}}" in c["argv"]]
            self.assertEqual(len(resolutions), 1, calls)
            self.assertEqual(resolutions[0]["cwd"], self.root)
            self.assertEqual(self.tags_of(resolutions[0]["argv"]), "e2e")
            self.assertEqual(resolutions[0]["argv"][-1], "./internal/...")

    def test_coverpkg_that_does_not_name_the_package_is_refused(self):
        # A -coverpkg that names only other packages leaves this one's blocks
        # exactly as uncovered as none would, so every mutant would be NOT
        # COVERED: the outcome the refusal exists to prevent.
        for flags in ("-i --coverpkg ./cmd/...", "-i --coverpkg ./internal/other/...",
                      "--integration --coverpkg=./cmd/tool,./internal/pkg/sub"):
            with self.subTest(flags=flags):
                proc, calls = self.run_script("./internal/pkg", flags=flags, env={"STUB_TEST_FILES": "0 0"})
                self.assert_refused_before_gremlins(proc, calls)
                self.assertEqual(self.of(calls, "test"), [])
                self.assertIn("does not name example.com/m/internal/pkg", proc.stderr)
                self.assertNotIn("measuring it through the module's other tests", proc.stdout)
                self.assertIn("GREMLINS_FLAGS='-i --coverpkg <pattern>', a pattern that names it", proc.stderr)

    def test_a_package_main_without_tests_is_refused_whatever_coverpkg_says(self):
        # No other package's test links a package main, so no -coverpkg covers
        # it and every mutant would be reported NOT COVERED.
        for flags in ("-i --coverpkg ./cmd/tool", "-i --coverpkg ./..."):
            with self.subTest(flags=flags):
                proc, calls = self.run_script("./cmd/tool", flags=flags,
                                              env={"STUB_PKG_NAME": "main", "STUB_TEST_FILES": "0 0"})
                self.assert_refused_before_gremlins(proc, calls)
                self.assertEqual(self.of(calls, "test"), [])
                self.assertIn("no other package's test can link", proc.stderr)
                self.assertNotIn("measuring it through the module's other tests", proc.stdout)
                self.assertNotIn("GREMLINS_FLAGS='-i --coverpkg", proc.stderr)
                self.assertIn("GREMLINS_FLAGS='--tags", proc.stderr)

    def test_coverpkg_go_cannot_resolve_is_refused_as_such(self):
        # A -coverpkg with an empty entry is one go list refuses outright,
        # which is not the same answer as a pattern that resolved and missed
        # the package, and the refusal says which it was.
        proc, calls = self.run_script("./internal/pkg", flags="-i --coverpkg ./internal/pkg,,./cmd/tool",
                                      env={"STUB_TEST_FILES": "0 0"})
        self.assert_refused_before_gremlins(proc, calls)
        self.assertEqual(self.of(calls, "test"), [])
        self.assertIn("go list could not resolve -coverpkg ./internal/pkg,,./cmd/tool", proc.stderr)
        self.assertIn('go: invalid package: ""', proc.stderr)
        self.assertNotIn("does not name", proc.stderr)

    def test_package_with_test_files_of_either_kind_is_measured(self):
        # The second case is a package whose only test file declares an
        # external test package (package x_test).
        for files in ("0 2", "2 0"):
            with self.subTest(files=files):
                proc, calls = self.run_script("./internal/pkg", env={"STUB_TEST_FILES": files})
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertNotIn("no test files", proc.stdout + proc.stderr)
                self.gremlins(proc, calls)

    def test_a_package_whose_directory_is_not_named_after_it_is_measured_where_it_is(self):
        # gremlins v0.6.0 ran the module root's tests for a package main, so
        # the script measured one through a copy whose directory ended in
        # "main". v0.10.2 names the package by the mutated file's directory
        # (internal/engine/engine.go, func pkgName), so nothing is written
        # into the module any more.
        for pkg, clause in (("./cmd/tool", "main"), ("./internal/pkg", "other")):
            with self.subTest(pkg):
                proc, calls = self.run_script(pkg, env={"STUB_PKG_NAME": clause})
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertEqual(self.gremlins(proc, calls)[-1], pkg)
                self.assertEqual([c["argv"][-1] for c in self.of(calls, "test")], [pkg])
                self.assertEqual(sorted(os.listdir(os.path.dirname(os.path.join(self.root, pkg)))),
                                 [os.path.basename(pkg)])

    def test_the_gate_is_the_command_gremlins_runs_against_each_mutant(self):
        # gremlins reads a failing run of that command as a killed mutant, so
        # the gate has to run it, under the same tags and over the same
        # packages: the target alone, its subtree when the caller's own
        # exclusion may leave a package below it to be mutated, and the whole
        # module under --integration. A -coverpkg is no part of it.
        pkg = "./internal/pkg"
        cases = [
            ("", {}, [], pkg),
            ("--tags e2e", {}, ["-tags", "e2e"], pkg),
            ("--coverpkg ./internal/...", {}, [], pkg),
            ("-E x", {}, [], pkg + "/..."),
            ("--exclude-files=x", {}, [], pkg + "/..."),
            ("", {"GREMLINS_UNLEASH_EXCLUDE_FILES": "x"}, [], pkg + "/..."),
            ("-i", {}, [], "./..."),
            ("-di", {}, [], "./..."),
            ("-i=false", {}, [], pkg),
            ("-di=true", {}, [], "./..."),
            ("-i -E x", {}, [], "./..."),
            ("--integration", {}, [], "./..."),
            ("--integration=true", {}, [], "./..."),
            # v0.6.0 never honored the variable. v0.10.2 reads it as a bool,
            # and a flag beats it.
            ("", {"GREMLINS_UNLEASH_INTEGRATION": "true"}, [], "./..."),
            ("", {"GREMLINS_UNLEASH_INTEGRATION": "0"}, [], pkg),
            ("--integration=false", {"GREMLINS_UNLEASH_INTEGRATION": "true"}, [], pkg),
            ("-i", {"GREMLINS_UNLEASH_INTEGRATION": "false"}, [], "./..."),
        ]
        for flags, env, tag_args, each in cases:
            with self.subTest(flags=flags, env=env):
                proc, calls = self.run_script(pkg, flags=flags, env=env)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                sequence = [c["argv"][0] for c in calls if c["argv"][:1] != ["list"]]
                self.assertEqual(sequence, ["mod", "install", "test", "run"])
                install = self.of(calls, "install")[0]
                self.assertEqual(install["argv"], ["install", GREMLINS])
                self.assertFalse(os.path.exists(install["gobin"]),
                                 "the directory gremlins was built into was left behind")
                self.assertEqual(self.of(calls, "mod", "download")[0]["cwd"], self.root)
                gate = self.of(calls, "test")[0]
                self.assertEqual(gate["argv"], ["test", "-count=1", "-vet=off"] + tag_args + ["-failfast", each])
                self.assertEqual(gate["cwd"], self.root)
        with self.subTest("the module root"):
            proc, calls = self.run_script(".")
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertEqual([c["argv"][-1] for c in self.of(calls, "test")], ["."])
        with self.subTest("the module root under the caller's own exclusion"):
            proc, calls = self.run_script(".", flags="-E x")
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertEqual([c["argv"][-1] for c in self.of(calls, "test")], ["./..."])
        # go list prints native paths, so on Windows the package directory
        # carries backslashes below the root, and the pattern must still be
        # the package written with slashes.
        with self.subTest("a package directory with backslashes"):
            proc, calls = self.run_script(pkg, env={"STUB_DIR_SEPARATOR": "\\"})
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            gate = self.of(calls, "test")[0]
            self.assertEqual(gate["argv"][-1], pkg)
            self.assertTrue(gate["pattern_dir_exists"], gate["argv"])

    def test_the_callers_goflags_are_left_alone(self):
        # -trimpath and a GOROOT used to be exported for the sake of the
        # copies of the module v0.6.0 ran its mutants in. v0.10.2 runs them in
        # the module, and -trimpath makes a test that finds its files through
        # runtime.Caller fail, so neither is set any more.
        for goflags in (None, "-mod=mod"):
            with self.subTest(goflags=goflags):
                proc, calls = self.run_script("./internal/pkg", env={} if goflags is None else {"GOFLAGS": goflags})
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertEqual({c["goflags"] for c in calls}, {goflags})

    def test_a_pattern_matching_several_packages_is_refused_by_name(self):
        # PKG is read as one package; a pattern that lists several used to be
        # read record by record as though it were one, and refused for a
        # reason about a package that does not exist.
        os.makedirs(os.path.join(self.root, "internal", "other"))
        with open(os.path.join(self.root, "internal", "other", "doc.go"), "w", encoding="utf-8") as fh:
            fh.write("package other\n")
        proc, calls = self.run_script("./internal/...")
        self.assert_refused_before_gremlins(proc, calls)
        self.assertEqual(self.of(calls, "test"), [])
        self.assertIn("./internal/... matches 2 packages, and this recipe measures one package at a time",
                      proc.stderr)

    def test_a_signal_ends_the_run_and_its_child_within_seconds(self):
        # bash runs no trap while it waits on a foreground child, so a SIGTERM
        # during gremlins would wait for the whole run. The child here ignores
        # SIGTERM and would sleep for a minute: the script has to end inside
        # the ten seconds `docker stop` allows, and leave the child dead
        # rather than orphaned.
        cases = [
            ("SIGTERM during the gate", signal.SIGTERM, "test", 143),
            ("SIGTERM during gremlins", signal.SIGTERM, "run", 143),
            ("SIGINT during gremlins", signal.SIGINT, "run", 130),
        ]
        for name, signum, during, status in cases:
            with self.subTest(name):
                proc, pid = self.start_script("./internal/pkg", {
                    "STUB_STARTED_ON": during,
                    "STUB_IGNORE_TERM": "1",
                    "STUB_TEST_SLEEP" if during == "test" else "STUB_GREMLINS_SLEEP": "60",
                })
                sent = time.monotonic()
                proc.send_signal(signum)
                out, err = proc.communicate(timeout=30)
                self.assertLess(time.monotonic() - sent, 9, "the script waited on its child")
                self.assertEqual(proc.returncode, status, out + err)
                self.assertEqual(os.listdir(self.tmp), [], "a temporary file was left behind")
                # The stand-in logs a call when it finishes, so neither the
                # child nor anything after it may be there.
                self.assertEqual(self.of(self.calls(), "run"), [], "gremlins ran to completion after the signal")
                gone = time.monotonic() + 3
                while time.monotonic() < gone:
                    try:
                        os.kill(pid, 0)
                    except ProcessLookupError:
                        break
                    time.sleep(0.05)
                with self.assertRaises(ProcessLookupError, msg="the child outlived the script"):
                    os.kill(pid, 0)

    def test_gremlins_is_given_time_to_stop_its_own_tests(self):
        # gremlins runs each go test in a process group of its own and stops
        # them itself on SIGTERM, so killing it before it has done so would
        # orphan them. The stand-in takes three seconds to leave.
        proc, _ = self.start_script("./internal/pkg", {
            "STUB_STARTED_ON": "run", "STUB_TERM_TAKES": "3", "STUB_GREMLINS_SLEEP": "60"})
        proc.send_signal(signal.SIGTERM)
        out, err = proc.communicate(timeout=30)
        self.assertEqual(proc.returncode, 143, out + err)
        self.assertTrue(os.path.exists(os.path.join(self.scratch, "started.left")),
                        "gremlins was killed before it could stop its tests")

    def test_gremlins_own_status_is_the_scripts(self):
        # A threshold of the caller's that is not met is a failed run.
        proc, calls = self.run_script("./internal/pkg", env={"STUB_GREMLINS_STATUS": "10"})
        self.gremlins(proc, calls)
        self.assertEqual(proc.returncode, 10, proc.stdout + proc.stderr)

    def test_a_suite_that_fails_is_refused_with_the_command_that_failed(self):
        cases = [
            ("", "go test -vet=off -failfast ./internal/pkg,"),
            ("--tags e2e -i", "go test -vet=off -tags e2e -failfast ./...,"),
        ]
        for flags, command in cases:
            with self.subTest(flags=flags):
                proc, calls = self.run_script("./internal/pkg", flags=flags, env={"STUB_TEST_FAIL": "1"})
                self.assert_refused_before_gremlins(proc, calls)
                self.assertIn("does not pass its own tests", proc.stderr)
                self.assertIn("--- FAIL: TestPlanted", proc.stderr)
                self.assertIn("the command that failed is " + command, proc.stderr)

    def test_a_package_is_measured_without_its_subtree_unless_the_caller_excludes(self):
        cases = [
            ("", {}, True),
            ("-E x", {}, False),
            ("--exclude-files=x", {}, False),
            ("--exclude-files x", {}, False),
            # gremlins reads `_` and `.` in a flag name as `-`.
            ("--exclude_files x", {}, False),
            ("-dE x", {}, False),
            ("", {"GREMLINS_UNLEASH_EXCLUDE_FILES": "x"}, False),
            # The root command's --silent and cobra's --help are switches
            # gremlins accepts in either spelling, so they pass through.
            ("-s", {}, True),
            ("-h", {}, True),
            ("-sdE x", {}, False),
            # The value-taking shorthands, in every spelling pflag reads a
            # value in: the next word, joined to the letter, or behind a
            # switch in a cluster.
            ("-S l", {}, True),
            ("-Sl", {}, True),
            ("-dS l", {}, True),
            ("-D main", {}, True),
            ("-o out.json", {}, True),
        ]
        for flags, env, default in cases:
            with self.subTest(flags=flags, env=env):
                proc, calls = self.run_script("./internal/pkg", flags=flags, env=env)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertEqual(self.gremlins(proc, calls),
                                 self.own_words(DEFAULT_BUDGET, DEFAULT_CEILING)
                                 + (["--exclude-files=/"] if default else []) + flags.split() + ["./internal/pkg"])

    def test_flags_the_script_cannot_read_are_refused(self):
        # A flag this reading does not know could be hiding a -t whose value
        # the gate would then not see.
        for flags, says in (("-x", "-x"), ("--tags", "--tags"), ("-dt", "-dt")):
            with self.subTest(flags=flags):
                proc, calls = self.run_script("./internal/pkg", flags=flags)
                self.assert_refused_before_gremlins(proc, calls)
                self.assertEqual(self.of(calls, "test"), [])
                self.assertIn("cannot read %s" % says, proc.stderr)

    def test_script_passes_shellcheck(self):
        shellcheck = shutil.which("shellcheck")
        if shellcheck is None:
            # A skip keeps the job green, so on a runner without shellcheck
            # this check would stop running and nobody would be told.
            # GitHub sets CI on every step; there a missing tool is a failure.
            if os.environ.get("CI"):
                self.fail("shellcheck is not installed, and CI must run this check rather than skip it")
            self.skipTest("shellcheck is not installed")
        result = subprocess.run([shellcheck, SCRIPT], capture_output=True, timeout=60, check=False)
        self.assertEqual(result.returncode, 0, result.stdout.decode() + result.stderr.decode())


if __name__ == "__main__":
    unittest.main()
