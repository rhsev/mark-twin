package twin

import (
	"bytes"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
)

// The fuzz targets check what the README and the comments in the code
// promise for any input, not only that nothing panics. `go test` runs them
// over their seeds; to search for new inputs, run one target at a time:
//
//	go test -run '^$' -fuzz '^FuzzBuildJob$' -fuzztime 60s -fuzzminimizetime 5s ./internal/twin
//
// Without -fuzzminimizetime the search can stand still for up to a minute
// while it shortens an input it wants to keep.
//
// An input that fails is written to testdata/fuzz and runs with every
// `go test` from then on.
//
// No target starts a program or opens a connection. twin reads sync-files
// through `grubber extract`, so the targets start where twin takes over: at
// the records grubber hands it. What they write stays below a directory
// from TempDir. BuildJob looks at the paths a record names, so Source and
// Target are set to directories below TempDir before it is called.
//
// Left out, because they only work against a real program or host: RunJob,
// RenderJob with a Cmd, DetectDrift, the ssh calls in remote.go and the
// remote half of ListBackups and RemoveBackups.

// Findings. A target skips the inputs of a finding until it is fixed; the
// input that showed it stays in testdata/fuzz. With TWIN_FUZZ_FINDINGS=1 in
// the environment nothing is skipped, and `go test` fails at each of them.
const (
	// A ".." in Path or Target-Path leads out of Source or Target. The README
	// calls Path "relative to Source" and Target-Path a "path under Target";
	// BuildJob joins them as written. With Delete, rsync then mirrors into a
	// directory above Target.
	// Input: testdata/fuzz/FuzzBuildJob/finding-dotdot
	findingDotDot = "finding: a .. in Path or Target-Path leaves Source or Target"

	// ParseStats takes any run of digits as an epoch. One that does not fit
	// into 64 bits reads as a time in the year 292277026596 where the comment
	// says that only a real epoch counts as a time.
	// Input: testdata/fuzz/FuzzRemoteAnswers/finding-huge-epoch
	findingHugeEpoch = "finding: digits beyond a 64-bit epoch read as a time"

	// ListBackups trims the name of a directory before it checks it. A
	// directory " 2025-06-01_000000" is listed as the run "2025-06-01_000000",
	// which is not there or is listed a second time. twin prune then reports a
	// removal that removes nothing.
	// Input: testdata/fuzz/FuzzBackups/finding-padded-name
	findingPaddedName = "finding: a directory whose name is a stamp with blanks around it is listed as a run"

	// IncludeList drops the slashes at the ends of an entry after it trimmed
	// the blanks, so "Skripte /" becomes "Skripte " and its filter matches
	// nothing. The entry is then missing on the target.
	// Inputs: testdata/fuzz/FuzzBuildJob/finding-include-blank,
	// testdata/fuzz/FuzzRecords/finding-include-blank
	findingIncludeBlank = "finding: an Include entry keeps a blank next to a slash it lost"

	// IsRemote takes "::" and ":a:/x" as ssh targets, and SplitRemote cuts at
	// the first colon, so the host is empty.
	// Input: testdata/fuzz/FuzzRemoteTarget/finding-empty-host
	findingEmptyHost = "finding: a target that starts with a colon is remote with an empty host"
)

func skipFinding(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("TWIN_FUZZ_FINDINGS") == "" {
		t.Skip(finding)
	}
}

// fuzzTree is a small source and target tree below TempDir.
type fuzzTree struct{ root, src, tgt string }

func newFuzzTree(f *testing.F) fuzzTree {
	f.Helper()
	root := f.TempDir()
	// macOS hands out /var/..., a symlink. The checks compare paths as text.
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	tr := fuzzTree{root: root, src: root + "/src", tgt: root + "/tgt"}
	old := time.Now().Add(-2 * time.Hour)
	for name, content := range map[string]string{
		"src/.gitconfig":             "[user]\n",
		"src/.config/fish/config":    "set -x A 1\n",
		"src/.config/fish/conf.d/l":  "local\n",
		"src/bin/flink":              "#!/bin/sh\n",
		"src/bin/Skripte/tool.sh":    "#!/bin/sh\n",
		"src/tmpl.conf":              "home={{dst.home}}\n",
		"tgt/.gitconfig":             "[user]\n\tname = x\n",
		"tgt/.config/fish/config":    "set -x A 1\n",
		"tgt/tmpl.conf":              "home=/book\n",
		"tgt/.twin-backup/keep/file": "kept\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			f.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			f.Fatal(err)
		}
		if strings.HasPrefix(name, "src/") {
			if err := os.Chtimes(p, old, old); err != nil {
				f.Fatal(err)
			}
		}
	}
	return tr
}

var fuzzVars = map[string]string{
	"src.home": "/Users/admin", "dst.home": "/book", "dst.mount": "/Volumes/book",
}

const fuzzRemoteTarget = "admin@host:/srv/data"

// hasDotDot reports whether p has a ".." path element.
func hasDotDot(p string) bool {
	return slices.Contains(strings.Split(p, "/"), "..")
}

// within reports whether p, read as a path, stays at or below root.
func within(root, p string) bool {
	root, p = path.Clean(root), path.Clean(p)
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

func count(args []string, s string) int {
	n := 0
	for _, a := range args {
		if a == s {
			n++
		}
	}
	return n
}

// checkJob holds a built job against what the README says about a block.
func checkJob(t *testing.T, tr fuzzTree, j *Job) {
	t.Helper()
	// Paths named in a definition are held in NFC.
	for name, v := range map[string]string{
		"Path": j.Path, "Source": j.Source, "Target": j.Target, "Target-Path": j.TargetPathField,
	} {
		if norm.NFC.String(v) != v {
			t.Errorf("%s is not in NFC: %q", name, v)
		}
	}
	// Sudo needs a remote target and never shares a block with Delete.
	if j.Sudo && (!j.IsRemote() || j.Delete) {
		t.Errorf("Sudo on a job that is local or deletes: remote=%v delete=%v", j.IsRemote(), j.Delete)
	}
	// Render is refused for remote targets and for a directory.
	if j.Render && (j.IsRemote() || j.Directory) {
		t.Errorf("Render on a job that is remote or a directory")
	}
	// Include on a file Path is refused at scan time.
	if len(j.Includes) > 0 && j.SourceExists && !j.Directory {
		t.Errorf("Include on a file Path: %q", j.Path)
	}
	for _, e := range j.Includes {
		if e != strings.TrimSpace(e) {
			skipFinding(t, findingIncludeBlank)
		}
	}
	for _, list := range [][]string{j.Excludes, j.Owned, j.Includes} {
		for _, e := range list {
			if e == "" || e != strings.TrimSpace(e) || strings.Contains(e, ",") {
				t.Errorf("list entry is empty, untrimmed or holds a comma: %q", e)
			}
		}
	}
	// Path is relative to Source, Target-Path a path under Target.
	if !within(j.Source, j.SourcePath()) {
		t.Errorf("source path %q is outside Source %q", j.SourcePath(), j.Source)
	}
	troot, tpath := j.Target, j.TargetPath()
	if j.IsRemote() {
		// The path of an ssh target may be relative to the home directory.
		_, troot = SplitRemote(troot)
		_, tpath = SplitRemote(tpath)
		troot, tpath = "/"+troot, "/"+tpath
	}
	if !within(troot, tpath) {
		t.Errorf("target path %q is outside Target %q", tpath, troot)
	}
	// A local job reads and writes below the tree of the test only.
	if !within(tr.src, j.SourcePath()) || (!j.IsRemote() && !within(tr.tgt, tpath)) {
		t.Errorf("job leaves the test tree: %q -> %q", j.SourcePath(), tpath)
	}
}

// checkRsyncArgs holds the rsync call of a job against the fields that ask
// for each option.
func checkRsyncArgs(t *testing.T, cfg *Config, j *Job, dryRun, force bool) {
	t.Helper()
	args := RsyncArgs(cfg, j, dryRun, force)
	if !slices.Equal(args, RsyncArgs(cfg, j, dryRun, force)) {
		t.Fatalf("two calls gave two argument lists")
	}
	if len(args) < 5 || args[0] != "rsync" {
		t.Fatalf("not an rsync call: %q", args)
	}
	opts, src, tgt := args[1:len(args)-2], args[len(args)-2], args[len(args)-1]
	// The two paths come last and are the job's own, both as a directory or
	// both as a file.
	if strings.TrimRight(src, "/") != strings.TrimRight(j.SourcePath(), "/") ||
		strings.TrimRight(tgt, "/") != strings.TrimRight(j.TargetPath(), "/") {
		t.Errorf("paths %q %q, want %q %q", src, tgt, j.SourcePath(), j.TargetPath())
	}
	// rsync mirrors a directory into a directory.
	if j.Directory && !(strings.HasSuffix(src, "/") && strings.HasSuffix(tgt, "/")) {
		t.Errorf("a directory job without the closing slashes: %q %q", src, tgt)
	}
	// No field of the block becomes a path or an option of its own.
	for _, o := range opts {
		if !strings.HasPrefix(o, "-") {
			t.Errorf("argument %q is neither an option nor one of the two paths", o)
		}
	}
	for opt, want := range map[string]bool{
		"--delete":                j.Delete,
		"--backup":                j.Delete,
		"--update":                !force,
		"--dry-run":               dryRun,
		"--rsync-path=sudo rsync": j.Sudo,
		"--chown=root:root":       j.Sudo,
		"--delete-excluded":       false,
	} {
		got := count(opts, opt)
		if (want && got != 1) || (!want && got != 0) {
			t.Errorf("%s stands %d times, wanted=%v", opt, got, want)
		}
	}
	// Every Exclude and Own entry is one --exclude, and they stand before
	// the Include filters: rsync takes the first rule that matches.
	firstInclude := len(opts)
	for i, o := range opts {
		if strings.HasPrefix(o, "--include=") {
			firstInclude = i
			break
		}
	}
	for _, ex := range j.AllExcludes() {
		i := slices.Index(opts, "--exclude="+ex)
		if i < 0 || i > firstInclude {
			t.Errorf("exclude %q is missing or stands after the includes", ex)
		}
	}
	if len(j.Includes) > 0 && opts[len(opts)-1] != "--exclude=*" {
		t.Errorf("an Include list must end in --exclude=*, got %q", opts[len(opts)-1])
	}
	if len(j.Includes) == 0 && firstInclude != len(opts) {
		t.Errorf("--include without an Include field")
	}
	// A Delete job backs up into <target>/.twin-backup/<stamp>, a name twin
	// prune recognises.
	if j.Delete {
		dir := strings.TrimPrefix(find(opts, "--backup-dir="), "--backup-dir=")
		root := j.Target
		if j.IsRemote() {
			_, root = SplitRemote(root)
		}
		if path.Dir(dir) != path.Clean(BackupDir(root)) {
			t.Errorf("backup dir %q is not in %q", dir, BackupDir(root))
		}
		// The backup directory itself is kept out of the transfer.
		if !slices.Contains(opts, "--exclude="+backupDirName+"/") {
			t.Errorf("a Delete job does not exclude %s", backupDirName)
		}
		if !stampName.MatchString(path.Base(dir)) {
			t.Errorf("backup run %q is not a name prune would list", path.Base(dir))
		}
	}
}

// FuzzBuildJob builds one block from fuzzed fields, the way a record of
// grubber carries them, and checks the job and its rsync call.
func FuzzBuildJob(f *testing.F) {
	tr := newFuzzTree(f)
	type seed struct {
		path, targetPath, exclude, own, include, cmd string
		flags                                        uint8
	}
	for _, s := range []seed{
		{".config/fish", "", "conf.d/local.fish", "", "", "", 0x20},
		{".local/share/fish/fish_history", "", "", "", "", "", 0x20},
		{".config/helix", "", "", "", "", "curl -s http://mi.lan/reload-helix", 0x20},
		{".gitconfig", "", "", "", "", "", 0x20},
		{"bin", "", "*.log, __pycache__/", "lazy-lock.json", "flink, Skripte/, tools/mkicon", "", 0x22},
		{"tmpl.conf", "out/tmpl.conf", "", "", "", "touch x", 0x28},
		{"bin", "/usr/local/bin", "", "", "", "ssh host 'systemctl restart x'", 0x25},
		{".", "", ".git/", "conf.d/l", "", "", 0x23},
		{"{{src.home}}/x", "{{dst.mount}}", "{{dst.home}}", "", "", "echo {{dst.home}}", 0x20},
		{"/abs/path", "//double", " a ,, b ", ",", "/, /x/ ,y//z", "", 0x60},
		{"Cafe\u0301", "u\u0308", "", "", "", "", 0x21},
		{"", "", "", "", "", "", 0},
	} {
		f.Add(s.path, s.targetPath, s.exclude, s.own, s.include, s.cmd, s.flags)
	}
	f.Fuzz(func(t *testing.T, p, targetPath, exclude, own, include, cmd string, flags uint8) {
		if hasDotDot(p) || hasDotDot(targetPath) {
			skipFinding(t, findingDotDot)
		}
		bit := func(n uint) bool { return flags&(1<<n) != 0 }
		remote, del, sudo, render := bit(0), bit(1), bit(2), bit(3)
		r := map[string]any{
			"Program": "p", "Path": p, "Source": tr.src, "Target": tr.tgt,
			"Exclude": exclude, "Own": own, "Include": include, "Cmd": cmd,
			"Delete": del, "Sudo": sudo, "Render": render,
			"_note_file": "/sync/home.md",
		}
		if targetPath != "" {
			r["Target-Path"] = targetPath
		}
		if remote {
			r["Target"] = fuzzRemoteTarget
		}
		if bit(4) {
			r["Verify"] = false
		}
		if bit(5) {
			r["Active"] = json.Number("1")
		}
		build := func() (*Job, error) {
			sub, err := SubstituteRecord(r, fuzzVars, recordContext(r))
			if err != nil {
				return nil, err
			}
			// A value from the config may hold a "..", too.
			if hasDotDot(str(sub["Path"])) || hasDotDot(str(sub["Target-Path"])) {
				skipFinding(t, findingDotDot)
			}
			return BuildJob(sub, fuzzVars)
		}
		j, err := build()
		j2, err2 := build()
		// The same block gives the same job.
		if !reflect.DeepEqual(j, j2) || (err == nil) != (err2 == nil) {
			t.Fatalf("two builds differ:\n%+v %v\n%+v %v", j, err, j2, err2)
		}
		if err != nil {
			if j != nil {
				t.Fatalf("a job next to an error: %v", err)
			}
			return
		}
		if j == nil {
			if p != "" {
				t.Fatalf("no job and no error for Path %q", p)
			}
			return
		}
		// The combinations the README says are refused never give a job.
		if (sudo && del) || (sudo && !remote) || (render && remote) {
			t.Fatalf("refused combination gave a job: sudo=%v delete=%v render=%v remote=%v", sudo, del, render, remote)
		}
		// A missing Active counts as 0.
		if !bit(5) && (j.Active != 0 || j.Status() != StatusDisabled) {
			t.Errorf("no Active, but Active=%d status=%s", j.Active, j.Status())
		}
		if j.Delete != del || j.Sudo != sudo || j.Render != render || j.SkipVerify != bit(4) {
			t.Errorf("a switch of the block did not arrive in the job")
		}
		checkJob(t, tr, j)
		cfg := NewConfig()
		checkRsyncArgs(t, cfg, j, bit(6), bit(7))
	})
}

// FuzzRecords takes the JSON `grubber extract` prints, a list of records,
// and follows it the way buildJobs does: decode, substitute, build, group.
func FuzzRecords(f *testing.F) {
	tr := newFuzzTree(f)
	f.Add([]byte(`[
  {"Active": 1, "Cmd": null, "Description": "Fish Shell configuration", "Exclude": "conf.d/local.fish",
   "Label": "mac-mini → macbook", "Path": ".config/fish", "Program": "Fish Shell",
   "Source": "/Users/admin", "Target": "/Volumes/macbook/Users/admin",
   "_line": 18, "_mtime": "2026-05-18T18:38:55Z", "_note_file": "/sync/home.md"},
  {"Active": 1, "Cmd": "curl -s http://mi.lan/reload-helix", "Description": "Helix editor config",
   "Exclude": null, "Path": ".config/helix", "Program": "Helix",
   "Source": "/Users/admin", "Target": "/Volumes/macbook/Users/admin", "_note_file": "/sync/home.md"},
  {"Active": 1, "Path": ".local/share/fish/fish_history", "Program": "Fish Shell",
   "Source": "/Users/admin", "Target": "/Volumes/macbook/Users/admin", "_note_file": "/sync/home.md"}
]`))
	f.Add([]byte(`[{"Active": "1", "Program": "bin", "Path": "bin", "Include": "flink, Skripte/",
   "Delete": true, "Source": "/s", "Target": "admin@vps:/usr/local", "_note_file": "/sync/vps.md"},
  {"Active": 1, "Program": "bin", "Path": "bin", "Sudo": true, "Target-Path": "/usr/local/bin",
   "Source": "/s", "Target": "admin@vps:/", "_note_file": "/sync/vps.md"}]`))
	f.Add([]byte(`[{"Active": 1.0, "Program": 7, "Path": 1.50, "Source": "/s", "Target": "/t", "Verify": false},
  {"Active": true, "Program": "x", "Path": "tmpl.conf", "Render": true, "Source": "/s", "Target": "/t"},
  {"Program": "list", "Path": "a", "Exclude": ["a", "b"], "Source": "/s", "Target": "/t"},
  {"Program": "map", "Path": {"a": 1}, "Source": "/s", "Target": "/t"},
  {"Program": "none"}, {}]`))
	f.Add([]byte(`[{"Active": 1, "Program": "t", "Path": "{{src.home}}", "Cmd": "echo {{nope}}", "Source": "/s", "Target": "/t"}]`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`null`))

	decode := func(data []byte) ([]map[string]any, bool) {
		var records []map[string]any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if dec.Decode(&records) != nil {
			return nil, false
		}
		return records, true
	}
	// place moves a record into the tree of the test. A list or a mapping
	// stays as it is, so that BuildJob refuses it.
	place := func(r map[string]any) {
		if r == nil {
			return
		}
		if s, ok := r["Source"]; ok && s != nil {
			if _, err := scalar(s, "", ""); err == nil && str(s) != "" {
				r["Source"] = tr.src
			}
		}
		if s, ok := r["Target"]; ok && s != nil {
			if _, err := scalar(s, "", ""); err == nil && str(s) != "" && !IsRemote(str(s)) {
				r["Target"] = tr.tgt
			}
		}
	}
	type outcome struct {
		job *Job
		err bool
	}
	run := func(t *testing.T, data []byte) ([]outcome, bool) {
		records, ok := decode(data)
		if !ok {
			return nil, false
		}
		var out []outcome
		for _, r := range records {
			place(r)
			sub, err := SubstituteRecord(r, fuzzVars, recordContext(r))
			if err != nil {
				out = append(out, outcome{err: true})
				continue
			}
			if hasDotDot(str(sub["Path"])) || hasDotDot(str(sub["Target-Path"])) {
				skipFinding(t, findingDotDot)
			}
			j, err := BuildJob(sub, fuzzVars)
			out = append(out, outcome{job: j, err: err != nil})

			// A list or a mapping where a single value belongs is an error.
			for _, field := range textFields {
				switch sub[field].(type) {
				case []any, map[string]any:
					if err == nil {
						t.Errorf("%s holds a list or mapping and BuildJob took it", field)
					}
				}
			}
			if err != nil {
				if j != nil {
					t.Errorf("a job next to an error: %v", err)
				}
				continue
			}
			// A record without Path, Source or Target is no job and no error.
			if str(sub["Path"]) == "" || str(sub["Source"]) == "" || str(sub["Target"]) == "" {
				if j != nil {
					t.Errorf("a job without Path, Source or Target")
				}
				continue
			}
			if j == nil {
				t.Errorf("no job and no error for a record with Path, Source and Target")
				continue
			}
			if _, has := sub["Active"]; !has && j.Active != 0 {
				t.Errorf("no Active, but Active=%d", j.Active)
			}
			// An unknown key is ignored.
			extra := map[string]any{"Zz-Unknown": "x", "path": "lower", "Unknown-List": []any{"a"}}
			for k, v := range sub {
				extra[k] = v
			}
			if je, err := BuildJob(extra, fuzzVars); err != nil || !reflect.DeepEqual(j, je) {
				t.Errorf("an unknown key changed the job: %v", err)
			}
			checkJob(t, tr, j)
			checkRsyncArgs(t, NewConfig(), j, true, false)
		}
		return out, true
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		first, ok := run(t, data)
		if !ok {
			return
		}
		// The same input gives the same jobs in the same order.
		second, _ := run(t, data)
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("two runs over one input differ")
		}
		var jobs []*Job
		for _, o := range first {
			if o.job != nil {
				jobs = append(jobs, o.job)
			}
		}
		checkGroup(t, jobs)
	})
}

// checkGroup holds Group against its order: programs by first appearance,
// the jobs of a program in the order of the file, every job once.
func checkGroup(t *testing.T, jobs []*Job) {
	t.Helper()
	type key struct{ program, file string }
	pos := map[*Job]int{}
	for i, j := range jobs {
		pos[j] = i
	}
	programs := Group(jobs)
	seen := map[*Job]bool{}
	keys := map[key]bool{}
	lastFirst := -1
	for _, p := range programs {
		if len(p.Jobs) == 0 {
			t.Fatalf("a program without jobs")
		}
		k := key{p.Jobs[0].Program, p.Jobs[0].SyncFile}
		if keys[k] {
			t.Errorf("program %q of %q stands twice", k.program, k.file)
		}
		keys[k] = true
		if pos[p.Jobs[0]] <= lastFirst {
			t.Errorf("programs are not in the order of their first block")
		}
		lastFirst = pos[p.Jobs[0]]
		last := -1
		for _, j := range p.Jobs {
			if seen[j] {
				t.Errorf("a job stands in two programs")
			}
			seen[j] = true
			if (key{j.Program, j.SyncFile}) != k {
				t.Errorf("a job of %q stands under %q", j.Program, k.program)
			}
			if pos[j] <= last {
				t.Errorf("the jobs of %q are not in the order of the file", k.program)
			}
			last = pos[j]
		}
		last = -1
		for _, j := range p.ActiveJobs() {
			if j.Active != 1 || pos[j] <= last {
				t.Errorf("ActiveJobs holds an inactive job or changes the order")
			}
			last = pos[j]
		}
	}
	if len(seen) != len(jobs) {
		t.Errorf("Group kept %d of %d jobs", len(seen), len(jobs))
	}
}

// FuzzSubstitute checks the {{token}} replacement of the block fields.
func FuzzSubstitute(f *testing.F) {
	for _, s := range []string{
		"{{src.home}}/x", "{{dst.mount}}{{dst.home}}", "echo {{nope}}", "{{}}", "{{{src.home}}}",
		"{{src.home}", "{ {src.home} }", "{{src.home}}}}", "{{{{src.home}}}}", "plain", "",
		"home={{dst.home}}\n", "{{dst.home\n}}", "{{ dst.home }}",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, value string) {
		out, err := Substitute(value, fuzzVars, "ctx")
		out2, err2 := Substitute(value, fuzzVars, "ctx")
		if out != out2 || (err == nil) != (err2 == nil) {
			t.Fatalf("two calls differ")
		}
		// With no vars at all, a text is an error exactly when it holds a
		// token.
		_, errNone := Substitute(value, map[string]string{}, "ctx")
		if (errNone != nil) != tokenPattern.MatchString(value) {
			t.Errorf("without vars: err=%v for %q", errNone, value)
		}
		if err != nil {
			if out != "" {
				t.Errorf("an error next to a result %q", out)
			}
			return
		}
		// Unknown tokens are an error, never left in place. The values of
		// fuzzVars hold no braces, so a token in the result was left there.
		if m := tokenPattern.FindString(out); m != "" {
			t.Errorf("token %q is left in %q", m, out)
		}
		// Text without a token is not touched.
		if !strings.Contains(value, "{{") && out != value {
			t.Errorf("text without a token changed: %q -> %q", value, out)
		}
		// A record goes through the same replacement, field by field.
		r := map[string]any{"Path": value, "Cmd": value, "Program": value}
		sub, err := SubstituteRecord(r, fuzzVars, "ctx")
		if err != nil || sub["Path"] != out || sub["Cmd"] != out {
			t.Errorf("SubstituteRecord differs from Substitute: %v", err)
		}
		// Program is no template field, and the record handed in is not changed.
		if sub["Program"] != value || r["Path"] != value {
			t.Errorf("SubstituteRecord touched Program or the record it was given")
		}
	})
}

// FuzzLists checks the comma-separated fields and the rsync filters an
// Include list becomes.
func FuzzLists(f *testing.F) {
	for _, s := range []string{
		"flink, Skripte/", "Skripte", "/Skripte", "Skripte/tool.sh", "*.log, __pycache__/",
		"flink,\nSkripte,\ntools/mkicon", "/, //, ,", "a/b/c, a/b, a", "a,a,a", "", " ",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, value string) {
		list := SplitList(value)
		for _, e := range list {
			if e == "" || e != strings.TrimSpace(e) || strings.Contains(e, ",") {
				t.Errorf("entry is empty, untrimmed or holds a comma: %q", e)
			}
		}
		// Splitting what was split gives the same list.
		if again := SplitList(strings.Join(list, ",")); !slices.Equal(list, again) {
			t.Errorf("SplitList is not stable: %q -> %q", list, again)
		}
		incs := IncludeList(value)
		for _, e := range incs {
			if e == "" || strings.HasPrefix(e, "/") || strings.HasSuffix(e, "/") {
				t.Errorf("Include entry is empty or keeps a slash at an end: %q", e)
			}
		}
		// Skripte, Skripte/ and /Skripte name the same thing.
		var slashed []string
		for _, e := range incs {
			slashed = append(slashed, "/"+e+"/")
		}
		if again := IncludeList(strings.Join(slashed, ",")); !slices.Equal(incs, again) {
			t.Errorf("slashes at the ends changed the list: %q -> %q", incs, again)
		}

		args := IncludeArgs(incs)
		if len(incs) == 0 {
			if args != nil {
				t.Errorf("no entries, but filters: %q", args)
			}
			return
		}
		// The list ends in --exclude=*, and everything before it is an
		// --include anchored at the transfer root.
		if args[len(args)-1] != "--exclude=*" {
			t.Errorf("the filters do not end in --exclude=*: %q", args)
		}
		seen := map[string]bool{}
		for _, a := range args[:len(args)-1] {
			if !strings.HasPrefix(a, "--include=/") {
				t.Errorf("filter %q is not an include at the root", a)
			}
			if seen[a] {
				t.Errorf("filter %q stands twice", a)
			}
			seen[a] = true
		}
		// Each entry matches as a file and as a directory with everything
		// below it, and its parent directories are let through.
		for _, e := range incs {
			if !seen["--include=/"+e] || !seen["--include=/"+e+"/***"] {
				t.Errorf("entry %q has no file or no directory filter", e)
			}
			for i, c := range e {
				if c == '/' && !seen["--include=/"+e[:i]+"/"] {
					t.Errorf("parent %q of %q is not let through", e[:i], e)
				}
			}
		}
	})
}

// FuzzSelects checks what a --file argument selects.
func FuzzSelects(f *testing.F) {
	for _, s := range [][2]string{
		{"home", "/sync/home.md"}, {"home.md", "/sync/home.md"}, {"home", "/sync/home_macbook.md"},
		{"*vps*", "/sync/milan_vps.md"}, {"hom?", "home.md"}, {"[a-", "home.md"}, {"", "x.md"},
		{"sync", "/sync/home.md"}, {"home", "home"}, {"a.md", "a.md.md"}, {"\\*", "*.md"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, name, file string) {
		ok, err := selects(name, file)
		if err != nil && ok {
			t.Errorf("selected next to an error")
		}
		// The empty name selects every file.
		if name == "" && (!ok || err != nil) {
			t.Errorf("the empty name did not select %q", file)
		}
		base := baseName(file)
		// A plain name selects the file of exactly that name, with or
		// without .md, and is never an error.
		if name != "" && !strings.ContainsAny(name, "*?[") {
			if err != nil || ok != (base == name || base == name+".md") {
				t.Errorf("plain name %q on %q: %v %v", name, file, ok, err)
			}
		}
		// Only the file name counts, never the directory above it.
		if base != "" && base != "/" && base != "." {
			ok2, err2 := selects(name, "/some/dir/"+base)
			if ok2 != ok || (err2 == nil) != (err == nil) {
				t.Errorf("the directory changed the answer for %q on %q", name, file)
			}
		}
		// A file is selected by its own name.
		if base != "" && !strings.ContainsAny(base, "*?[\\") {
			if ok, err := selects(base, file); !ok || err != nil {
				t.Errorf("%q does not select itself", base)
			}
		}
	})
}

// unquoteSh reads a word the way a POSIX shell does, for the two forms
// ShellEsc writes: text in single quotes and \' between them. ok is false
// for anything else, which a shell would read as more than one plain word.
func unquoteSh(word string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(word); {
		switch {
		case word[i] == '\'':
			end := strings.IndexByte(word[i+1:], '\'')
			if end < 0 {
				return "", false
			}
			b.WriteString(word[i+1 : i+1+end])
			i += end + 2
		case strings.HasPrefix(word[i:], `\'`):
			b.WriteByte('\'')
			i += 2
		default:
			return "", false
		}
	}
	return b.String(), true
}

// FuzzRemoteTarget checks how a Target is read as an ssh target and how a
// path is quoted for the shell on the far side.
func FuzzRemoteTarget(f *testing.F) {
	for _, s := range []string{
		"admin@host:/srv/data", "host:/path", "host:", "/Volumes/book", "/a:b", "a/b:c", ":x",
		"user@host:rel/path", "host:/it's here", "h:/a b/$(x)/`y`/;z", "", "'", "''", `\'`,
		"host:/a:b", "C:\\x", "über@höst:/päth",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, target string) {
		remote := IsRemote(target)
		// A target is remote when a colon stands before the first slash.
		head, _, _ := strings.Cut(target, "/")
		want := strings.LastIndex(head, ":") > 0
		if remote != want {
			t.Errorf("IsRemote(%q) = %v, want %v", target, remote, want)
		}
		host, p := SplitRemote(target)
		if remote {
			if host == "" {
				skipFinding(t, findingEmptyHost)
			}
			if host == "" || strings.Contains(host, "/") || strings.Contains(host, ":") || host+":"+p != target {
				t.Errorf("SplitRemote(%q) = %q %q", target, host, p)
			}
			j := &Job{Source: "/s", Path: "x", Target: target}
			if !j.IsRemote() {
				t.Errorf("the job of a remote target is local")
			}
			// The path on the far side stays below the path of the target.
			_, full := SplitRemote(j.TargetPath())
			if !hasDotDot(p) && !within("/"+p, "/"+full) {
				t.Errorf("target path %q is outside %q", full, p)
			}
			// The backup directory is the one twin prune reads.
			bh, bdir := SplitRemote(BackupDir(target))
			if bh != host || path.Base(bdir) != backupDirName {
				t.Errorf("BackupDir(%q) = %q %q", target, bh, bdir)
			}
			// ssh gets the fixed options first, then the host, then the command.
			args := sshArgs(host, "ls", "-1", ShellEsc(p))
			if n := len(sshOpts); !slices.Equal(args[:n], sshOpts) || args[n] != host || len(args) != n+4 {
				t.Errorf("sshArgs = %q", args)
			}
		}
		// The shell on the far side reads a quoted argument back as it was.
		esc := ShellEsc(target)
		if got, ok := unquoteSh(esc); !ok || got != target {
			t.Errorf("ShellEsc(%q) = %q, a shell reads %q (one word: %v)", target, esc, got, ok)
		}
	})
}

// FuzzRemoteAnswers checks the parsers for what the scripts on the far
// side print.
func FuzzRemoteAnswers(f *testing.F) {
	for _, s := range []string{
		"/a\t1700000000\n/b\t-\n/c\t\n", "/a\t1700000000\r\n", "no tab\n", "\t\n", "/a\t12x\n",
		"/a\t-1\n", "/a\tFile: x\n  Size: 1\n", "rsync\tok\nstat\tok\ndate\tok\nmd5\t-\nmd5sum\tok\n",
		"/a\t1\n/a\t-\n", "/p\twith\ttabs\t5\n", "",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, out string) {
		stats := ParseStats(out)
		if !reflect.DeepEqual(stats, ParseStats(out)) {
			t.Fatalf("two calls differ")
		}
		// What the last line about a path says is what holds.
		last := map[string]string{}
		for _, line := range strings.Split(out, "\n") {
			if p, m, ok := strings.Cut(strings.TrimRight(line, "\r"), "\t"); ok {
				last[p] = m
			}
		}
		if len(last) != len(stats) {
			t.Errorf("%d paths answered, %d read", len(last), len(stats))
		}
		for p, m := range last {
			st, ok := stats[p]
			if !ok {
				t.Errorf("path %q is missing", p)
				continue
			}
			// "-" is a missing path. Only a real epoch counts as a time,
			// and an empty one is unknown, not 1970.
			n, err := strconv.ParseInt(m, 10, 64)
			digits := m != "" && strings.Trim(m, "0123456789") == ""
			switch {
			case m == "-":
				if st.Exists || st.Mtime != nil {
					t.Errorf("%q is missing and reads as there", p)
				}
			case digits && err == nil:
				if !st.Exists || st.Mtime == nil || st.Mtime.Unix() != n {
					t.Errorf("%q: epoch %q read as %v", p, m, st.Mtime)
				}
			case digits:
				// More digits than an epoch can have.
				skipFinding(t, findingHugeEpoch)
				if !st.Exists || st.Mtime != nil {
					t.Errorf("%q: %q is no epoch and reads as %v", p, m, st.Mtime)
				}
			default:
				if !st.Exists || st.Mtime != nil {
					t.Errorf("%q: %q is no epoch and reads as %v", p, m, st.Mtime)
				}
			}
		}

		tools := ParsePreflight(out)
		for tool, have := range tools {
			if have != (last[tool] == "ok") {
				t.Errorf("tool %q: %v, the answer says %q", tool, have, last[tool])
			}
		}
		if len(tools) != len(last) {
			t.Errorf("%d tools answered, %d read", len(last), len(tools))
		}
	})
}

// FuzzRsyncOutput checks the readers of rsync's itemized output. They
// decide whether a Cmd runs and which files count as changed on the target.
func FuzzRsyncOutput(f *testing.F) {
	for _, s := range []string{
		"sending incremental file list\n>f+++++++++ a.txt\ncd+++++++++ dir/\n\nsent 120 bytes  received 35 bytes\ntotal size is 5\n",
		">f.st...... lib/foo.rb\n>f..t...... same.rb\n.f...p..... perms\n.d..tp..... ./\n*deleting   old.txt\n",
		"<f.st...... up\nhf+++++++++ hard\ncL+++++++++ link -> x\n", "created directory /tmp/x\n",
		">f+++++++++ name with spaces \r\n", "rsync: command not found\n", "\ncmd: touch x\nok\nskipped: target is newer\n",
		">f\n>f x\n*deleting\n", "", "(dry-run) would create /x\n", ">f.sT...... big\n",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, out string) {
		entries := ParseItemized(out)
		if !reflect.DeepEqual(entries, ParseItemized(out)) {
			t.Fatalf("two calls differ")
		}
		for _, e := range entries {
			if e.Rel == "" || strings.Contains(e.Rel, "\n") || !strings.Contains(out, e.Rel) {
				t.Errorf("entry path %q is empty, spans lines or is not in the output", e.Rel)
			}
			if e.Kind == KindAttrs || e.Kind == "" {
				t.Errorf("an attribute-only line came through as an entry: %+v", e)
			}
		}
		// A line that is read as a change makes the run count as a transfer,
		// which is what lets a Cmd run.
		moved := Transferred(out)
		if len(entries) > 0 && !moved {
			t.Errorf("%d changes read, but nothing counts as transferred", len(entries))
		}

		sum := Summarize(out)
		// The summary holds lines of the output only, in their order.
		rest := strings.SplitAfter(out, "\n")
		for _, line := range strings.SplitAfter(sum, "\n") {
			if line == "" {
				continue
			}
			i := slices.Index(rest, line)
			if i < 0 {
				t.Fatalf("summary line %q is not in the output, or out of order", line)
			}
			rest = rest[i+1:]
		}
		// Every line that describes a change survives it.
		if Transferred(sum) != moved {
			t.Errorf("Transferred is %v before the summary and %v after", moved, Transferred(sum))
		}
		if !reflect.DeepEqual(ParseItemized(sum), entries) {
			t.Errorf("the summary lost or changed an itemized line:\n%q\n%q", entries, ParseItemized(sum))
		}
		// A summary of a summary is the same text.
		if again := Summarize(sum); again != sum {
			t.Errorf("Summarize is not stable: %q -> %q", sum, again)
		}
	})
}

// FuzzBackups checks twin prune on a local target: which directories count
// as backup runs, which of them are old, and that removing touches nothing
// else. Everything happens in a directory of its own below TempDir.
func FuzzBackups(f *testing.F) {
	root := f.TempDir()
	f.Add("2026-01-01_120000\n2026-11-30_235959\nkeep\n.hidden\n2026-01-01_12000\n", int64(1790000000), "2026-01-01_120000")
	f.Add("2026-13-45_999999\n0000-00-00_000000\n2026-01-01_12000x\n", int64(1790000000), "../x")
	f.Add("2025-06-01_000000\n2025-06-02_000000\nfile.txt\n", int64(0), "keep")
	f.Add("", int64(1790000000), "")
	n := 0
	f.Fuzz(func(t *testing.T, names string, cutoffUnix int64, stray string) {
		n++
		target := filepath.Join(root, strconv.Itoa(os.Getpid()), strconv.Itoa(n))
		backups := BackupDir(target)
		if err := os.MkdirAll(backups, 0o755); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(target) }()
		// A file next to the backup directory: prune must never touch it.
		outside := filepath.Join(target, "data.txt")
		if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Every name becomes a directory with a file in it; every third
		// usable name a plain file. A name the file system refuses is left out.
		for i, name := range strings.Split(names, "\n") {
			if name == "" || name == "." || name == ".." || len(name) > 100 || strings.ContainsAny(name, "/\x00") {
				continue
			}
			p := filepath.Join(backups, name)
			if i%3 == 2 {
				_ = os.WriteFile(p, []byte("f"), 0o644)
				continue
			}
			if os.Mkdir(p, 0o755) == nil {
				_ = os.WriteFile(filepath.Join(p, "kept"), []byte("k"), 0o644)
			}
		}
		listing := func() map[string]bool {
			entries, err := os.ReadDir(backups)
			if err != nil {
				t.Fatal(err)
			}
			out := map[string]bool{}
			for _, e := range entries {
				out[e.Name()] = e.IsDir()
			}
			return out
		}
		before := listing()
		for name := range before {
			if trimmed := strings.TrimSpace(name); trimmed != name && stampName.MatchString(trimmed) {
				skipFinding(t, findingPaddedName)
			}
		}

		runs, err := ListBackups(target)
		if err != nil {
			t.Fatalf("ListBackups: %v", err)
		}
		// Only directories with a name twin wrote itself count, each once,
		// oldest first.
		if !sort.StringsAreSorted(runs) {
			t.Errorf("runs are not sorted: %q", runs)
		}
		for i, r := range runs {
			if !stampName.MatchString(r) || !before[r] {
				t.Errorf("%q is listed and is no backup run", r)
			}
			if i > 0 && runs[i-1] == r {
				t.Errorf("%q is listed twice", r)
			}
		}
		for name, isDir := range before {
			if isDir && stampName.MatchString(name) && !slices.Contains(runs, name) {
				t.Errorf("backup run %q is not listed", name)
			}
		}

		// Old runs are runs from the list, stamped before the cutoff. A name
		// that does not parse as a time is kept.
		cutoff := time.Unix(cutoffUnix%4102444800, 0)
		old := OldBackups(runs, cutoff)
		for _, o := range old {
			ts, err := time.ParseInLocation(stampLayout, o, time.Local)
			if !slices.Contains(runs, o) || err != nil || !ts.Before(cutoff) {
				t.Errorf("%q counts as old (cutoff %s, parse error %v)", o, cutoff, err)
			}
		}

		// A name that is no backup run stops the removal before anything goes.
		if !stampName.MatchString(stray) {
			if err := RemoveBackups(target, append(slices.Clone(old), stray)); err == nil {
				t.Errorf("RemoveBackups took %q", stray)
			}
			if !reflect.DeepEqual(listing(), before) {
				t.Errorf("a refused removal changed the backup directory")
			}
		}

		if err := RemoveBackups(target, old); err != nil {
			t.Fatalf("RemoveBackups: %v", err)
		}
		// The old runs are gone, and nothing else is.
		after := listing()
		for name := range before {
			if _, still := after[name]; still == slices.Contains(old, name) {
				t.Errorf("%q: still there = %v, old = %v", name, still, slices.Contains(old, name))
			}
		}
		if len(after) != len(before)-len(old) {
			t.Errorf("%d entries before, %d old, %d after", len(before), len(old), len(after))
		}
		if _, err := os.Stat(outside); err != nil {
			t.Errorf("a file outside the backup directory is gone: %v", err)
		}
		// What is left is not old.
		left, _ := ListBackups(target)
		if again := OldBackups(left, cutoff); len(again) != 0 {
			t.Errorf("old runs are left after the removal: %q", again)
		}
	})
}

// FuzzPreview checks the readers of a sync-file's text: the frontmatter
// twin add reads, and the excerpt the preview shows for one block.
func FuzzPreview(f *testing.F) {
	dir := f.TempDir()
	files, err := filepath.Glob("../../examples/*.md")
	if err != nil || len(files) == 0 {
		f.Fatalf("no example sync-files: %v", err)
	}
	for _, p := range files {
		data, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(data), ".config/fish")
	}
	f.Add("---\nActive: 1\nSource: {{src.home}}\nTarget: \"{{dst.mount}}\"\n---\n\n# T\n\nintro\n\n## A\n\nnotes\n\n```yaml\nProgram: A\nPath: a\n```\n\nafter\n\n### B\n\n```yml\nPath: b\n```\n", "a")
	f.Add("---\r\nActive: 1\r\n---\r\n## A\r\n```yaml\r\nPath: a\r\n```\r\n", "a")
	f.Add("---\nSource: {{nope}}\n---\n", "x")
	f.Add("---\n- a\n- b\n---\n```yaml\nPath: [a\n```\n", "[a")
	f.Add("no frontmatter\n\n```yaml\nPath: 1.0\n```", "1.0")
	f.Add("---\n", "")
	n := 0
	f.Fuzz(func(t *testing.T, content, target string) {
		fm, body := SplitFrontmatter(content)
		// Without frontmatter the text is the body. With it, the frontmatter
		// keeps its fences and both parts are text of the file.
		if fm == "" {
			if body != content {
				t.Errorf("no frontmatter, but the body differs from the text")
			}
		} else {
			if !strings.HasPrefix(fm, "---\n") || !strings.HasSuffix(fm, "---") {
				t.Errorf("frontmatter lost a fence: %q", fm)
			}
			if !strings.HasSuffix(content, body) || !strings.HasPrefix(content, "---") {
				t.Errorf("the body is not the end of the text")
			}
			if !strings.Contains(content, strings.TrimSuffix(strings.TrimPrefix(fm, "---\n"), "---")) {
				t.Errorf("the frontmatter is not text of the file: %q", fm)
			}
		}

		lines := splitLines(body)
		isLine := map[string]bool{"": true}
		isTrimmed := map[string]bool{"": true}
		for _, l := range lines {
			isLine[l] = true
			isTrimmed[strings.TrimSpace(l)] = true
		}
		// The intro and the entry of a block consist of lines of the file.
		// The intro is trimmed at both ends.
		for _, l := range strings.Split(ExtractIntro(lines), "\n") {
			if !isLine[l] && !isTrimmed[strings.TrimSpace(l)] {
				t.Errorf("intro line %q is not in the file", l)
			}
		}
		section := ExtractSectionFor(lines, target)
		if section != ExtractSectionFor(lines, target) {
			t.Fatalf("two calls differ")
		}
		if section != "" {
			for _, l := range strings.Split(section, "\n") {
				if !isLine[l] {
					t.Errorf("entry line %q is not in the file", l)
				}
			}
			// The entry ends with its block, a yaml fence and its closing one.
			sl := strings.Split(section, "\n")
			if strings.TrimSpace(sl[len(sl)-1]) != "```" || !strings.Contains(section, "```yaml") {
				t.Errorf("the entry does not end in a yaml block: %q", section)
			}
		}

		// twin add reads the frontmatter from the file. An unknown token in
		// Source or Target is its only error.
		n++
		file := filepath.Join(dir, strconv.Itoa(os.Getpid())+"-"+strconv.Itoa(n)+".md")
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Remove(file) }()
		meta, err := Frontmatter(file, fuzzVars)
		if err != nil {
			if meta != nil || !strings.Contains(err.Error(), "unknown template token") {
				t.Errorf("Frontmatter: %v", err)
			}
			return
		}
		if meta != nil && !strings.HasPrefix(content, "---\n") {
			t.Errorf("frontmatter read from a file that has none")
		}
		for _, k := range []string{"Source", "Target"} {
			if s, ok := meta[k].(string); ok && tokenPattern.MatchString(s) {
				t.Errorf("%s keeps a token: %q", k, s)
			}
		}
		// The compact preview is built from the same parts.
		compact := ExtractCompact(file, target)
		if section != "" && !strings.Contains(compact, section) {
			t.Errorf("the preview lacks the entry of %q", target)
		}
	})
}
