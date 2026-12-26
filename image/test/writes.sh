# Runs in the VM: writes FILL_MB to the scratch disk while it asks a public DNS
# server five times a second, and reports the longest time without an answer.
# With READ_ROOT, it also keeps reading programs from the root disk.
exec python3 -I - <<'PY'
import os, select, socket, subprocess, time
work = "/opt/actions-runner/_work"
query = b"\x00\x01\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x06github\x03com\x00\x00\x01\x00\x01"
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setblocking(False)
began = last = time.monotonic()
sent = answered = 0
gaps, fill = [], None
def until(end, running=lambda: True):
    global last, sent, answered
    ask = 0
    while time.monotonic() < end and running():
        now = time.monotonic()
        if now >= ask:
            ask = now + 0.2
            sent += 1
            try:
                s.sendto(query, ("1.1.1.1", 53))
            except OSError:
                pass  # The queue is full: that is what we look for.
        if select.select([s], [], [], 0.05)[0]:
            s.recv(2048)
            answered += 1
            now = time.monotonic()
            gaps.append((now - last, last - began))
            last = now
def report(phase):
    gaps.append((time.monotonic() - last, last - began))
    print(f"NETWORK {phase}: {answered} of {sent} answers, longest silences:",
          ", ".join(f"{g:.1f} s at {at:.0f} s" for g, at in sorted(gaps, reverse=True)[:3]), flush=True)
    gaps.clear()
until(began + 10)
report("before writing")
if not answered:
    raise SystemExit("no network, so this proves nothing")
mb = int(os.environ["FILL_MB"])
fill = subprocess.Popen(["dd", "if=/dev/zero", f"of={work}/fill", "bs=1M", f"count={mb}", "conv=fsync", "status=none"])
if os.environ.get("READ_ROOT"):
    # Started before the disk gets slow; needs nothing from it but what it reads.
    reader = subprocess.Popen(["sudo", "python3", "-I", "-c", """
import glob, os
files = [f for f in glob.glob("/usr/bin/*") + glob.glob("/usr/lib/**/*.so*", recursive=True) if os.path.isfile(f)]
while not os.path.exists("/dev/shm/done"):
    for f in files:
        if os.path.exists("/dev/shm/done"): break
        d = os.open(f, os.O_RDONLY)
        while os.read(d, 1 << 16): pass
        os.posix_fadvise(d, 0, 0, os.POSIX_FADV_DONTNEED)
        os.close(d)
"""])
until(began + 600, lambda: fill.poll() is None)
print(f"wrote {mb} MB in {time.monotonic() - began - 10:.0f} s, dd ended with {fill.poll()}")
until(time.monotonic() + 20)
report("while writing and after")
open("/dev/shm/done", "w").close()
PY
