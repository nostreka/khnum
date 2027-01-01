#!/bin/bash
# Run from the repository root with an Ubuntu Noble amd64 cloud image
# and the official Caddy .deb. Only the disposable guest installs packages.
set -eu
umask 022
image=$(realpath "$1")
lab=$(mktemp -d)
trap 'rm -rf "$lab"' EXIT
mkdir "$lab/seed" "$lab/data"
CGO_ENABLED=0 go build -o "$lab/data/khnum" .
cp "$2" "$lab/data/caddy.deb"
cd "$lab"
printf 'instance-id: plan-test\nlocal-hostname: lab-01\n' >seed/meta-data
cat >seed/user-data <<'CLOUD'
#cloud-config
users: []
bootcmd:
  - systemctl mask --now --no-block snapd.service snapd.socket snapd.seeded.service serial-getty@ttyS0.service
runcmd:
  - mkdir /lab
  - mount -o ro LABEL=LAB /lab
  - bash /lab/check >/dev/ttyS0 2>&1 || echo LAB-FAILED >/dev/ttyS0
  - poweroff
CLOUD
cat >data/check <<'GUEST'
set -eu
umask 022
cd /lab
test "$(hostname)" = lab-01
dpkg -i caddy.deb >/dev/null
mkdir -p /var/empty
systemd-run --unit=backend python3 -m http.server 9000 --bind 127.0.0.1 --directory /var/empty
cat >/tmp/desired.yaml <<'YAML'
version: 1
machines:
  lab-01:
    roles:
      caddy:
        routes:
          - listen: 127.0.0.1:8080
            upstream: 127.0.0.1:9000
YAML
file=/etc/caddy/Caddyfile
printf 'http://:8080 {\n\tbind 127.0.0.1\n\treverse_proxy 127.0.0.1:9000\n}\n' >"$file"
chmod 644 "$file"
systemctl enable --now caddy
systemctl restart caddy
for i in {1..20}; do curl -fsI http://127.0.0.1:8080/ && break; sleep 1; done
snapshot() {
    stat -c '%i %s %a %u %g %y %z' "$file"
    sha256sum "$file"
    systemctl show caddy -p MainPID -p ActiveEnterTimestampMonotonic -p UnitFileState
    curl -fsS http://127.0.0.1:2019/config/ | sha256sum
    dpkg-query -W caddy
}
plan() {
    snapshot >/tmp/before
    result=0
    runuser -u nobody -- ./khnum plan /tmp/desired.yaml >/tmp/result || result=$?
    cat /tmp/result
    test "$result" = "$1"
    snapshot | diff /tmp/before -
}
plan 0
grep -q '"changes":\[\]' /tmp/result
chmod 664 "$file"
plan 1
grep -q '"resource":"/etc/caddy/Caddyfile permissions"' /tmp/result
chmod 644 "$file"
cp "$file" /tmp/original
echo '# local edit' >>"$file"
plan 1
grep -q '"resource":"/etc/caddy/Caddyfile"' /tmp/result
if grep -q '"resource":"running config"' /tmp/result; then exit 1; fi
cp /tmp/original "$file"
# Keep the requested file intact but change the running upstream.
sed s/9000/9001/ "$file" >/tmp/stale
caddy reload --adapter caddyfile --config /tmp/stale
plan 1
grep -q '"resource":"running config"' /tmp/result
if grep -q '"resource":"/etc/caddy/Caddyfile"' /tmp/result; then exit 1; fi
grep -q 'HTTP 502' /tmp/result
systemd-run --unit=old-backend python3 -m http.server 9001 --bind 127.0.0.1 --directory /var/empty
for i in {1..20}; do curl -fsI http://127.0.0.1:8080/ && break; sleep 1; done
plan 1
grep -q '"resource":"running config"' /tmp/result
grep -q '"value":"200"' /tmp/result
chmod 600 "$file"
plan 1
grep -q 'permission denied' /tmp/result
mv "$file" /tmp/saved
result=0
runuser -u nobody -- ./khnum plan /tmp/desired.yaml >/tmp/result || result=$?
test "$result" = 1
grep -q '"actual":"absent"' /tmp/result
cat >>/tmp/desired.yaml <<'YAML'
      disk_health:
        arrays: [md0]
        drives: []
YAML
runuser -u nobody -- ./khnum plan /tmp/desired.yaml >/tmp/result || test "$?" = 1
cat /tmp/result
grep -q '"resource":"khnum-disk-health.socket","actual":"absent"' /tmp/result
grep -q '"resource":"/etc/khnum/disk-health.json","actual":"absent"' /tmp/result
# A proxy request could activate the same unsafe executable as a direct HEAD.
probe=/usr/local/libexec/khnum-disk-health
install -D -m 0777 /bin/true "$probe"
caddy reload --adapter caddyfile --config /tmp/saved
for attrs in '0:0 0777' '65534:65534 0755'; do
    runuser -u nobody -- ./khnum plan /tmp/desired.yaml >/tmp/result || test "$?" = 1
    cat /tmp/result
    grep -Fq "\"actual\":\"$attrs\"" /tmp/result
    grep -q 'HEAD http://127.0.0.1:8080/: disk probe' /tmp/result
    grep -q 'GET http://127.0.0.1:9000/: disk probe' /tmp/result
    chown 65534:65534 "$probe"
    chmod 755 "$probe"
done
chown root:root "$probe"
runuser -u nobody -- ./khnum plan /tmp/desired.yaml >/tmp/result || test "$?" = 1
cat /tmp/result
grep -q '"source":"HEAD http://127.0.0.1:8080/","value":"200"' /tmp/result
grep -q 'GET http://127.0.0.1:9000/: invalid disk probe answer' /tmp/result
echo LAB-PASSED
GUEST
chmod 755 data
chmod 644 data/check
genisoimage -quiet -rock -joliet -volid cidata -output seed.img seed
genisoimage -quiet -rock -joliet -volid LAB -output data.img data
timeout 240 qemu-system-x86_64 -accel kvm -m 1536 -smp 2 -nic user,restrict=on -nographic -no-reboot \
    -drive "file=$image,format=qcow2,if=virtio,snapshot=on" \
    -drive file=seed.img,format=raw,if=virtio,readonly=on \
    -drive file=data.img,format=raw,if=virtio,readonly=on >console 2>&1 || { grep -B 15 LAB-FAILED console || tail -30 console; exit 1; }
grep -E 'LAB-|^\{' console || true
grep -q '^LAB-PASSED' console || { grep -B 15 LAB-FAILED console || tail -30 console; exit 1; }
