# Runs with bash in the VM. The runner's single-use configuration arrives as the
# first line of the standard input, and goes on in an environment variable, which
# only this user and root in the VM can see. Nothing secret is ever an argument.
IFS= read -r config || true
[ -n "$config" ] || { echo "no runner configuration arrived" >&2; exit 64; }
cd "$HOME/actions-runner" && [ -x run.sh ] || { echo "the image has no runner in ~/actions-runner" >&2; exit 65; }

# With job control, the runner gets a process group of its own. Tart's agent ends
# the group of this script when the connection to it breaks.
set -m
(
  ACTIONS_RUNNER_INPUT_JITCONFIG=$config ./run.sh >"$HOME/runner.log" 2>&1
  # The VM's end is how the Mac learns that the job is over.
  sudo -n shutdown -h now
) </dev/null >/dev/null 2>&1 &
echo started
