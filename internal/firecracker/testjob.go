//go:build linux

package firecracker

import (
	"context"
	"crypto/rand"
	_ "embed"
	"fmt"
	"strings"
	"time"
)

//go:embed testjob.sh
var testJob string

// TestJob runs a script of ours in a VM of the size jobs get: internet, files,
// Docker. It is not a job from GitHub, and proves nothing about that side. The
// error has the end of the script's output.
func (b *Backend) TestJob(ctx context.Context, cpus, memoryMB int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	token := rand.Text()
	out, err := b.runScriptWith(ctx, script{text: "token=" + token + "\n" + testJob, cpus: cpus, memoryMB: memoryMB, runner: b.presentRunner()})
	out = strings.TrimSpace(out)
	passed := strings.HasSuffix(out, "passed "+token)
	if err == nil && passed {
		return nil
	}
	if len(out) > 600 {
		out = out[len(out)-600:]
	}
	if err != nil {
		return fmt.Errorf("%w; its output ended with %q", err, out)
	}
	return fmt.Errorf("its output ended with %q", out)
}
