package shop

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
)

// runScript is /work/.workshop/run.sh: packages, setup, then the command
// (a job) or a wait (a workspace). Plain POSIX sh, so it runs on Debian,
// Alpine, Fedora, Arch and the rest.
const runScript = `#!/bin/sh
# Workshop run script. It is the same on both backends.
W=/work
. "$W/.workshop/env.sh"
mkdir -p "$W/out"
say() { echo "== workshop: $*"; }
finish() { echo "$1" > "$W/.workshop/exit"; say "exit $1"; exit "$1"; }
say "run $WORKSHOP_RUN on $(uname -n) ($(uname -m)), image $WORKSHOP_IMAGE"
if [ -s "$W/.workshop/packages" ]; then
  P=$(cat "$W/.workshop/packages")
  say "installing: $P"
  if command -v apt-get >/dev/null 2>&1; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq && apt-get install -y -qq --no-install-recommends $P
  elif command -v apk >/dev/null 2>&1; then apk add --no-cache $P
  elif command -v dnf >/dev/null 2>&1; then dnf install -y -q $P
  elif command -v microdnf >/dev/null 2>&1; then microdnf install -y $P
  elif command -v yum >/dev/null 2>&1; then yum install -y -q $P
  elif command -v zypper >/dev/null 2>&1; then zypper -n -q install $P
  elif command -v pacman >/dev/null 2>&1; then pacman -Sy --noconfirm --needed $P
  else say "this image has no package manager Workshop knows (apt, apk, dnf, yum, zypper, pacman)"; false
  fi || { say "installing packages failed"; finish 97; }
fi
cd "$W/repo/$WORKSHOP_DIR" 2>/dev/null || cd "$W/$WORKSHOP_DIR" 2>/dev/null || cd "$W"
if [ -s "$W/.workshop/setup.sh" ]; then
  say "setup"
  sh -e "$W/.workshop/setup.sh" || { rc=$?; say "setup failed"; finish "$rc"; }
fi
if [ "$WORKSHOP_KEEP" = 1 ]; then
  if [ -s "$W/.workshop/start.sh" ]; then
    say "starting the app"
    ( sh "$W/.workshop/start.sh"; say "the app stopped (exit $?)" ) &
  fi
  say "ready"
  while :; do sleep 3600; done
fi
say "command"
sh "$W/.workshop/command.sh"
finish $?
`

// forgeScript is what a Forgejo runner job fetches first. It unpacks the
// run's files, runs run.sh, and sends the log, /work/out and the exit code
// back to Workshop. JOB_URL carries a one-off key for this run only.
const forgeScript = `#!/bin/sh
set -u
get() { if command -v curl >/dev/null 2>&1; then curl -fsSL "$1"; else wget -qO- "$1"; fi; }
post() { # part, file, extra query
  if command -v curl >/dev/null 2>&1; then
    curl -fsS -X POST -H "Content-Type: application/octet-stream" --data-binary "@$2" "$JOB_URL/report?part=$1$3" >/dev/null
  else
    wget -qO- --header="Content-Type: application/octet-stream" --post-file="$2" "$JOB_URL/report?part=$1$3" >/dev/null
  fi
}
get "$JOB_URL/in.tar" > /tmp/workshop-in.tar || { echo "== workshop: could not fetch the run's files from Workshop"; exit 1; }
tar -xf /tmp/workshop-in.tar -C / || { echo "== workshop: could not unpack the run's files"; exit 1; }
rm -f /tmp/workshop-in.tar
sh /work/.workshop/run.sh 2>&1 | tee /work/output.log
rc=$(cat /work/.workshop/exit 2>/dev/null || echo 1)
post log /work/output.log "" || echo "== workshop: could not send the log back"
if [ -n "$(ls -A /work/out 2>/dev/null)" ]; then
  tar -czf /tmp/workshop-out.tgz -C /work out && post out /tmp/workshop-out.tgz "" || echo "== workshop: could not send /work/out back"
fi
: > /tmp/workshop-empty
post done /tmp/workshop-empty "&exit=$rc" || echo "== workshop: could not tell Workshop the result"
exit "$rc"
`

// shellQuote makes s one single-quoted sh word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func envScript(id string, s Spec) string {
	var b strings.Builder
	b.WriteString("# made by Workshop\n")
	keep := "0"
	if s.Keep {
		keep = "1"
	}
	fmt.Fprintf(&b, "export WORKSHOP_RUN=%s WORKSHOP_IMAGE=%s WORKSHOP_KEEP=%s WORKSHOP_DIR=%s WORKSHOP_OUT=/work/out\n",
		shellQuote(id), shellQuote(s.Image), keep, shellQuote(s.Dir))
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(s.Env[k]))
	}
	return b.String()
}

// tarBuilder writes a tar of the /work tree.
type tarBuilder struct {
	tw    *tar.Writer
	size  int64
	max   int64
	dirs  map[string]bool
	mtime time.Time
}

func newTar(w io.Writer, max int64) *tarBuilder {
	return &tarBuilder{tw: tar.NewWriter(w), max: max, dirs: map[string]bool{}, mtime: time.Now()}
}

func (t *tarBuilder) dir(p string) error {
	if p == "." || p == "/" || t.dirs[p] {
		return nil
	}
	if err := t.dir(path.Dir(p)); err != nil {
		return err
	}
	t.dirs[p] = true
	return t.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: p + "/", Mode: 0o777, ModTime: t.mtime})
}

func (t *tarBuilder) file(p string, mode int64, data []byte) error {
	t.size += int64(len(data))
	if t.size > t.max {
		return fmt.Errorf("the run's files are over %d MB (WORKSHOP_MAX_IN_MB)", t.max>>20)
	}
	if err := t.dir(path.Dir(p)); err != nil {
		return err
	}
	if err := t.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Mode: mode, Size: int64(len(data)), ModTime: t.mtime}); err != nil {
		return err
	}
	_, err := t.tw.Write(data)
	return err
}

// repo copies a Forgejo .tar.gz archive (one top folder) under work/repo.
func (t *tarBuilder) repo(gz io.Reader) error {
	zr, err := gzip.NewReader(gz)
	if err != nil {
		return fmt.Errorf("repo archive: %w", err)
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("repo archive: %w", err)
		}
		name := strings.TrimPrefix(h.Name, "./")
		_, rest, ok := strings.Cut(name, "/")
		if !ok || rest == "" {
			continue
		}
		rel, err := cleanRel(strings.TrimSuffix(rest, "/"))
		if err != nil {
			continue // outside the tree
		}
		dst := "work/repo/" + rel
		switch h.Typeflag {
		case tar.TypeDir:
			if err := t.dir(dst); err != nil {
				return err
			}
		case tar.TypeReg:
			t.size += h.Size
			if t.size > t.max {
				return fmt.Errorf("the repo is over %d MB (WORKSHOP_MAX_IN_MB): put big data in a package or a smaller repo", t.max>>20)
			}
			if err := t.dir(path.Dir(dst)); err != nil {
				return err
			}
			mode := int64(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			if err := t.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: dst, Mode: mode, Size: h.Size, ModTime: h.ModTime}); err != nil {
				return err
			}
			if _, err := io.CopyN(t.tw, tr, h.Size); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Links stay inside the tree or are dropped.
			target := path.Clean(path.Join(path.Dir(rel), h.Linkname))
			if strings.HasPrefix(h.Linkname, "/") || target == ".." || strings.HasPrefix(target, "../") {
				continue
			}
			if err := t.dir(path.Dir(dst)); err != nil {
				return err
			}
			if err := t.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: dst, Linkname: h.Linkname, ModTime: h.ModTime}); err != nil {
				return err
			}
		}
	}
}

// buildIn makes the tar unpacked at / in the run: work/.workshop/* (scripts),
// work/repo (the repo, if any) and the request's files.
func buildIn(id string, s Spec, repo io.Reader, max int64) ([]byte, error) {
	var buf bytes.Buffer
	t := newTar(&buf, max)
	if err := t.dir("work/out"); err != nil {
		return nil, err
	}
	files := []struct {
		name string
		mode int64
		data string
	}{
		{"work/.workshop/run.sh", 0o755, runScript},
		{"work/.workshop/env.sh", 0o644, envScript(id, s)},
		{"work/.workshop/packages", 0o644, strings.Join(s.Packages, " ")},
		{"work/.workshop/setup.sh", 0o755, s.Setup},
		{"work/.workshop/command.sh", 0o755, s.Command},
	}
	if s.start != "" {
		files = append(files, struct {
			name string
			mode int64
			data string
		}{"work/.workshop/start.sh", 0o755, s.start})
	}
	for _, f := range files {
		if err := t.file(f.name, f.mode, []byte(f.data)); err != nil {
			return nil, err
		}
	}
	if repo != nil {
		if err := t.repo(repo); err != nil {
			return nil, err
		}
	}
	base := "work/"
	if s.Repo != "" {
		base = "work/repo/"
	}
	names := make([]string, 0, len(s.Files))
	for p := range s.Files {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		rel, err := cleanRel(p)
		if err != nil {
			return nil, err
		}
		if err := t.file(base+rel, fileMode(rel), []byte(s.Files[p])); err != nil {
			return nil, err
		}
	}
	names = names[:0]
	for p := range s.FilesB64 {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		rel, err := cleanRel(p)
		if err != nil {
			return nil, err
		}
		data, err := base64.StdEncoding.DecodeString(s.FilesB64[p])
		if err != nil {
			return nil, fmt.Errorf("files_b64 %q: not base64", p)
		}
		if err := t.file(base+rel, fileMode(rel), data); err != nil {
			return nil, err
		}
	}
	if err := t.tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fileMode(p string) int64 {
	if strings.HasSuffix(p, ".sh") {
		return 0o755
	}
	return 0o644
}

// dockerOptions is the container options line a Forgejo runner gets.
func dockerOptions(s Spec, g GPU) string {
	opts := []string{fmt.Sprintf("--cpus %g", s.CPUs), fmt.Sprintf("--memory %dm", s.MemoryMB), "--pids-limit 4096"}
	if s.ShmMB > 0 {
		opts = append(opts, fmt.Sprintf("--shm-size %dm", s.ShmMB))
	}
	if s.GPU != "" {
		for _, d := range g.Devices {
			opts = append(opts, "--device "+d)
		}
		for _, gid := range g.GIDs {
			opts = append(opts, "--group-add "+gid)
		}
		if g.Seccomp {
			opts = append(opts, "--security-opt seccomp=unconfined")
		}
		if g.NVIDIA {
			opts = append(opts, "--gpus all")
		}
	}
	return strings.Join(opts, " ")
}

// buildContext writes the repo archive (gzipped, one top folder) as the plain
// tar a Docker build reads.
func buildContext(w io.Writer, gz io.Reader, max int64) error {
	zr, err := gzip.NewReader(gz)
	if err != nil {
		return fmt.Errorf("repo archive: %w", err)
	}
	tr, tw := tar.NewReader(zr), tar.NewWriter(w)
	var size int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return tw.Close()
		}
		if err != nil {
			return fmt.Errorf("repo archive: %w", err)
		}
		_, rest, ok := strings.Cut(strings.TrimPrefix(h.Name, "./"), "/")
		if !ok || rest == "" {
			continue
		}
		rel := path.Clean(rest)
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
			continue
		}
		out := &tar.Header{Typeflag: h.Typeflag, Name: rel, Linkname: h.Linkname, Mode: h.Mode & 0o777, ModTime: h.ModTime}
		switch h.Typeflag {
		case tar.TypeDir:
			out.Name += "/"
		case tar.TypeReg:
			if size += h.Size; size > max {
				return fmt.Errorf("the repo is over %d MB (WORKSHOP_MAX_IN_MB)", max>>20)
			}
			out.Size = h.Size
		case tar.TypeSymlink:
		default:
			continue
		}
		if err := tw.WriteHeader(out); err != nil {
			return err
		}
		if out.Size > 0 {
			if _, err := io.CopyN(tw, tr, out.Size); err != nil {
				return err
			}
		}
	}
}
