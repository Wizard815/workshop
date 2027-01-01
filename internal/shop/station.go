package shop

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wizard815/workshop/internal/docker"
)

// A station is an app built from a forge repo and run as a workspace (or a
// job): pick a repo and a branch, Workshop builds the Dockerfile on its own
// Docker, runs the image with the same limits as any run, and removes the
// image when the run ends. A build gets only the repo: no keys, no settings.

// imagePrefix names built images. No registry answers on localhost inside
// Workshop, so a missing one is never fetched from somewhere else.
const imagePrefix = "localhost/station/"

// checkStation checks the station fields of a request.
func (s Spec) checkStation(c Caller) error {
	l := c.Limits
	deny := func(what, limit string) error {
		return fmt.Errorf("%s may not %s (%s in WORKSHOP_LIMITS_%s)", c.Name, what, limit, strings.ToUpper(c.Name))
	}
	if s.Build != "" {
		if s.Repo == "" {
			return errors.New("build needs repo: a forge repo with a Dockerfile")
		}
		if _, err := cleanRel(s.Build); err != nil {
			return fmt.Errorf("build: %w", err)
		}
		if !c.Owner && !l.Build {
			return deny("build images", "build=on")
		}
	} else if strings.HasPrefix(s.Image, imagePrefix) {
		return fmt.Errorf("image %s: built images belong to the run that built them; use build", s.Image)
	}
	if s.Preview != 0 {
		// A build may leave ports to the image, so they are checked then too.
		if !s.Keep || (s.Build == "" && !slices.Contains(s.Ports, s.Preview)) {
			return fmt.Errorf("preview %d: one of a workspace's ports", s.Preview)
		}
		if !c.Owner && !l.Preview {
			return deny("give a workspace its own web port", "preview=on")
		}
	}
	if s.Settings != "" {
		if !reName.MatchString(s.Settings) {
			return fmt.Errorf("settings %q: lower-case letters, digits, - and _", s.Settings)
		}
		if !c.Owner && !slices.Contains(l.Settings, s.Settings) && !slices.Contains(l.Settings, "*") {
			return deny("use the settings "+s.Settings, "settings="+s.Settings)
		}
	}
	return nil
}

// placeStation keeps station runs on this Workshop: images are built here,
// and settings and web ports don't travel to nodes or runners.
func (s *Shop) placeStation(sp Spec) (Spec, error) {
	if sp.Build == "" && sp.Settings == "" && sp.Preview == 0 {
		return sp, nil
	}
	if s.dk == nil {
		return sp, errors.New("build, settings and preview need Workshop's own Docker")
	}
	if (sp.Backend != "" && sp.Backend != "auto" && sp.Backend != "local") || (sp.Node != "" && sp.Node != "auto" && sp.Node != "here") {
		return sp, errors.New("build, settings and preview work only here, not on nodes or runners")
	}
	sp.Backend, sp.Node, sp.CPUNode, sp.CPUOrder = "local", "here", "", nil
	if sp.Settings != "" {
		if _, err := s.settings(sp.Settings); err != nil {
			return sp, err
		}
	}
	return sp, nil
}

// settings reads <data>/settings/<name>.env: NAME=value lines, # comments.
func (s *Shop) settings(name string) (map[string]string, error) {
	if !reName.MatchString(name) {
		return nil, fmt.Errorf("settings %q: lower-case letters, digits, - and _", name)
	}
	f, err := os.Open(filepath.Join(s.cfg.DataDir, "settings", name+".env"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no saved settings %q: the owner saves them in the settings folder of Workshop's data", name)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	env := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if k = strings.TrimSpace(k); !ok || !reEnv.MatchString(k) {
			return nil, fmt.Errorf("settings %s, line %d: write NAME=value", name, n)
		}
		env[k] = v
	}
	return env, sc.Err()
}

// stationIn is inTar with the saved settings added to the environment (the
// request's own env wins; the run's spec keeps neither the names nor the
// values) and the app's start command.
func (s *Shop) stationIn(ctx context.Context, r *Run, start string) ([]byte, error) {
	c := *r
	if r.Spec.Settings != "" {
		env, err := s.settings(r.Spec.Settings)
		if err != nil {
			return nil, err
		}
		for k, v := range r.Spec.Env {
			env[k] = v
		}
		c.Spec.Env = env
	}
	if start != "" {
		// A workspace starts it and stays; a job runs it as its command.
		if c.Spec.Keep {
			c.Spec.start = start
		} else {
			c.Spec.Command = start
		}
	}
	return s.inTar(ctx, &c)
}

// stationImage names a run's image. Names keep only what an image name takes.
func stationImage(caller, repo, id string) string {
	clean := func(v string) string {
		v = strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
				return r
			}
			return '-'
		}, strings.ToLower(v))
		if v = strings.Trim(v, "-"); v == "" {
			return "x"
		}
		return v
	}
	return imagePrefix + clean(caller) + "/" + clean(path.Base(repo)) + ":" + id
}

// buildStation builds the run's image and fills in what the request left to
// it: the ports the image says it serves, and the command that starts it.
func (s *Shop) buildStation(ctx context.Context, r *Run) (*Run, string, error) {
	id := r.ID
	ctx, cancel := context.WithTimeout(ctx, time.Duration(r.Spec.Minutes)*time.Minute)
	defer cancel()
	log := func(msg string) { s.appendLog(id, "== workshop: "+msg+"\n") }
	if s.fj == nil {
		return r, "", errors.New("build needs Forgejo (FORGE_URL, FORGE_TOKEN)")
	}
	// A mirror only syncs now and then; ask for the newest first.
	if synced, err := s.fj.Sync(ctx, r.Spec.Repo); err != nil {
		log("couldn't sync the mirror, so this builds what the forge already has: " + err.Error())
	} else if synced {
		log("synced the mirror")
	}
	rc, err := s.fetchRepo(ctx, r.Spec)
	if err != nil {
		return r, "", err
	}
	defer rc.Close()
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(buildContext(pw, rc, s.cfg.MaxInMB<<20)) }()
	defer pr.Close()
	log("building " + r.Spec.Build + " from " + r.Spec.Repo + " " + r.Spec.Ref)
	// Marked first, so a build that stops half way is cleaned up too.
	s.set(id, func(x *Run) { x.Built = x.Spec.Image })
	err = s.dk.Build(ctx, docker.BuildSpec{
		Tag: r.Spec.Image, Dockerfile: r.Spec.Build, CPUs: r.Spec.CPUs, MemoryMB: r.Spec.MemoryMB,
		NoNetwork: r.NoBuildNet,
	}, pr, &logWriter{s: s, id: id})
	if err != nil {
		return r, "", err
	}
	img, err := s.dk.ImageConfig(ctx, r.Spec.Image)
	if err != nil {
		return r, "", err
	}
	if r.Spec.Keep && len(r.Spec.Ports) == 0 && r.AutoPorts {
		ports := img.Ports
		if len(ports) > maxPorts {
			ports = ports[:maxPorts]
		}
		s.set(id, func(x *Run) {
			x.Spec.Ports = ports
			if x.Spec.Preview == 0 && x.AutoPreview && len(ports) > 0 {
				x.Spec.Preview = ports[0]
			}
		})
	}
	var start string
	if r.Spec.Command == "" {
		argv := append(append([]string{}, img.Entrypoint...), img.Cmd...)
		if len(argv) == 0 {
			return r, "", errors.New("the image says nothing to run: give command")
		}
		for i := range argv {
			argv[i] = shellQuote(argv[i])
		}
		start = "exec " + strings.Join(argv, " ")
		if img.WorkDir != "" {
			start = "cd " + shellQuote(img.WorkDir) + " && " + start
		}
	} else if r.Spec.Keep {
		start = r.Spec.Command
	}
	r, _ = s.get(id)
	if r.Spec.Preview != 0 && !slices.Contains(r.Spec.Ports, r.Spec.Preview) {
		return r, "", fmt.Errorf("preview %d: not one of the ports %v", r.Spec.Preview, r.Spec.Ports)
	}
	return r, start, nil
}

// removeBuilt deletes the images of finished runs.
func (s *Shop) removeBuilt() {
	s.mu.Lock()
	var gone []Run
	for _, r := range s.runs {
		if r.Built != "" && !r.Active() {
			gone = append(gone, *r)
		}
	}
	s.mu.Unlock()
	for _, r := range gone {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := s.dk.RemoveImage(ctx, r.Built)
		cancel()
		// A container still going away keeps it; the next round tries again.
		if err == nil || docker.NotFound(err) {
			s.set(r.ID, func(x *Run) { x.Built = "" })
		}
	}
}
