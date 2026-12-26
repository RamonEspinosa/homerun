package cli

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
)

// holds names what keeps a job in its VM here.
func holds() string {
	if runtime.GOOS == "darwin" {
		return "Tart or macOS"
	}
	return "Firecracker or Linux"
}

func publicRisk() string {
	return strings.Replace(risk, "HOLDS", holds(), 1)
}

const risk = `Anyone on GitHub can open a pull request in a public repo. Its code then runs on
this machine, in a VM of its own:
- The VM is all that holds it. A flaw in HOLDS that lets a job out would
  be open to anybody, not only to people you trust with your repo. Safest is a machine
  that serves no private repos and holds nothing else.
- It uses your internet connection. What it does comes from your address, and it can
  print that address in a log that everybody can read.
- It can keep your machine busy. A job of a public repo is ended after 6 hours.
Jobs for pull requests get no cache, so they start slower and cannot read what other
jobs left. Let GitHub ask you before it runs code from people outside your project.`

func approvalSettings(t config.Target) string { return t.URL() + "/settings/actions" }

// isPublic asks GitHub for the number of a public repo. It is 0 for a private one. For an organization the answer is no: none can be allowed.
func isPublic(ctx context.Context, api *githubapi.Client, t config.Target) (id int64, err error) {
	err = api.CheckPrivate(ctx, t)
	if public := new(githubapi.PublicError); errors.As(err, &public) && !public.Group {
		if public.ID == 0 {
			return 0, fmt.Errorf("GitHub did not say which repo %s is", t)
		}
		return public.ID, nil
	}
	return 0, err
}

// allowPublic shows the risk of a public repo and, once a person agrees, notes that in
// the settings. The flag stands for that where nobody can be asked.
func (u *ui) allowPublic(s *config.Settings, t config.Target, id int64, agreed bool, flag string) error {
	u.warn("Public repo", "%s\n%s\n    %s", t, indent(publicRisk()), approvalSettings(t))
	if !agreed {
		if err := u.confirm(fmt.Sprintf("Let jobs of %s run on this machine?", t), "Strangers can send some of them.", flag); err != nil {
			return err
		}
	}
	s.AllowPublic(t.String(), id)
	return nil
}

var errNameRepo = errors.New("name the repo, as owner/repo")

// refusePublic takes an allowance back. It asks GitHub nothing: it must always work.
func (u *ui) refusePublic(p config.Paths, s config.Settings, targets []config.Target) error {
	if len(targets) == 0 {
		return errNameRepo
	}
	for _, t := range targets {
		if !s.HasRepo(t.String()) {
			return fmt.Errorf("%s is not listed; see `%s repo list`", t, app.Name)
		}
		s.AllowPublic(t.String(), 0)
	}
	if err := config.Save(p, s); err != nil {
		return err
	}
	for _, t := range targets {
		u.ok("Changed", "%s gets no more jobs while it is public. Running ones finish first", t)
	}
	return nil
}
