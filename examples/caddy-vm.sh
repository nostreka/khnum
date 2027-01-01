#!/bin/bash
# Run from the repository root with an Ubuntu Noble amd64 cloud image, the
# smartmontools .deb from Noble and the official Caddy .deb. Only the disposable
# guest installs packages.
set -eu
umask 022
image=$(realpath "$1")
lab=$(mktemp -d)
trap 'rm -rf "$lab"' EXIT
mkdir "$lab/seed" "$lab/data"
CGO_ENABLED=0 go build -o "$lab/data/khnum" .
cp "$2" "$lab/data/smartmontools.deb"
cp "$3" "$lab/data/caddy.deb"
cd "$lab"
truncate -s 64M drive
printf 'instance-id: caddy-test\nlocal-hostname: lab-01\n' >seed/meta-data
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
set -eu -o pipefail
umask 077
cd /root
test "$(hostname)" = lab-01
install -m 755 /lab/khnum /usr/local/bin/khnum

# A local package source, since the guest has no network. The earlier version
# is the same program under another number.
mkdir -m 755 /srv/repo
new=$(dpkg-deb -f /lab/caddy.deb Version)
old=2.0.0
dpkg-deb -R /lab/caddy.deb unpacked
sed -i "s/^Version: .*/Version: $old/" unpacked/DEBIAN/control
chmod 755 unpacked unpacked/DEBIAN
dpkg-deb -Zgzip -z1 -b unpacked /srv/repo/caddy-old.deb >/dev/null
install -m 644 /lab/caddy.deb /lab/smartmontools.deb /srv/repo/
(
    cd /srv/repo
    for deb in *.deb; do
        dpkg-deb -f "$deb"
        printf 'Filename: ./%s\nSize: %s\nSHA256: %s\n\n' "$deb" "$(stat -c %s "$deb")" "$(sha256sum "$deb" | cut -d ' ' -f 1)"
    done
) >/srv/repo/Packages
chmod 644 /srv/repo/*
rm -rf /etc/apt/sources.list.d/* /etc/apt/sources.list
echo 'deb [trusted=yes] file:/srv/repo ./' >/etc/apt/sources.list
chmod 644 /etc/apt/sources.list

for i in 0 1; do
    truncate -s 64M "member$i"
    losetup "/dev/loop10$i" "member$i" 2>/dev/null || { mknod "/dev/loop10$i" b 7 "10$i"; losetup "/dev/loop10$i" "member$i"; }
done
mdadm --create /dev/md0 --run --level=1 --raid-devices=2 --metadata=1.2 /dev/loop100 /dev/loop101
mdadm --wait /dev/md0 || true

apt-get -qq update

# declare VERSION PORT
declare_proxy() {
    cat >desired.yaml <<YAML
version: 1
machines:
  lab-01:
    roles:
      disk_health:
        arrays: [md0]
        drives: [/dev/nvme0n1]
      caddy:
        version: '$1'
        routes:
          - listen: 127.0.0.1:$2
            upstream: 127.0.0.1:9000
YAML
}
basis=/var/lib/khnum/basis.yaml
file=/etc/caddy/Caddyfile
plan() {
    args=
    test ! -e "$basis" || args="--basis $basis"
    result=0
    khnum plan $args desired.yaml >plan.json || result=$?
    cat plan.json
    test "$result" = "$1"
}
# apply ID ROLE [--now]
apply() {
    scope=$(python3 -c 'import json, sys; print(next((p["scope"] for p in json.load(open("plan.json"))["policy"] if p["role"] == sys.argv[1]), "none"))' "$2")
    khnum apply --id "$1" --role "$2" --accept "$scope" "${@:3}" desired.yaml | tee result
}
fails() { if "$@" >failure 2>&1; then cat failure; exit 1; fi; cat failure; }
has() { grep -q -- "$1" "$2" || { echo "missing $1 in $2"; exit 1; }; }
lacks() { ! grep -q -- "$1" "$2" || { echo "unexpected $1 in $2"; exit 1; }; }
pid() { systemctl show caddy -p MainPID -p ActiveEnterTimestampMonotonic; }
proxied() {
    curl -fsS -D headers "http://127.0.0.1:$1/" | grep -q '{"raid": "ok", "smart": "ok"}'
    grep -qi '^via: .*caddy' headers
    # A client can use any name that leads to the listener.
    curl -fsS -H 'Host: front.example' "http://127.0.0.1:$1/" | grep -q '"raid": "ok"'
}
closed() { result=0; curl -sS "http://127.0.0.1:$1/" 2>/dev/null || result=$?; test "$result" = 7; }
occupy() {
    systemd-run --quiet --unit="occupied-$1" python3 -m http.server "$1" --bind 127.0.0.1 --directory /srv
    for i in {1..50}; do ! curl -fsI "http://127.0.0.1:$1/" >/dev/null 2>&1 || break; sleep 0.1; done
}

echo '== both roles on a clean machine'
declare_proxy "$old" 8080
plan 1
apply disks disk_health
plan 1
has '"role":"caddy","scope":"[^"]*","risk":"routine"' plan.json
apply install caddy
has '"effect":"written"' result
has '"done":\["/etc/caddy/Caddyfile","package caddy","hold caddy","unit caddy.service","running config"\]' result
lacks '"problems"' result
proxied 8080
# One start and no reload, so the package never served its default site.
journalctl -u caddy >journal
test "$(grep -c 'Started caddy.service' journal)" = 1
lacks 'Reloading caddy.service' journal
closed 80
test "$(dpkg-query -W -f '${Version} ${db:Status-Want}' caddy)" = "$old hold"
apt-mark showhold | grep -qx caddy
test "$(stat -c '%U:%G %a' "$file")" = 'root:root 644'

echo '== the same declaration again'
pid >before
plan 0
fails apply again caddy
has 'nothing to change' failure

echo '== another port'
declare_proxy "$old" 8081
plan 1
has '"risk":"disruptive","requires_approval":false,"requires_window":true' plan.json
sha256sum "$file" >sum
fails apply waits caddy
has 'pass --now' failure
sha256sum -c sum
proxied 8080
apply port caddy --now
has '"effect":"written"' result
has '"done":\["/etc/caddy/Caddyfile","running config"\]' result
has '"source":"connect 127.0.0.1:8080","value":"closed"' result
has '"source":"HEAD http://127.0.0.1:8081/ via","value":"1.1 Caddy"' result
lacks '"problems"' result
proxied 8081
closed 8080
pid | diff before -
plan 0

echo '== an edit by somebody else'
cp -p "$file" saved
echo '# local' >>"$file"
declare_proxy "$old" 8082
plan 1
fails apply edited caddy --now
has 'policy does not allow' failure
tail -n 1 "$file" | grep -qx '# local'
cp -p saved "$file"

echo '== a configuration that Caddy rejects'
# Real addresses always adapt, so let the program refuse this port.
mv /usr/bin/caddy /usr/bin/caddy.real
cat >/usr/bin/caddy <<'SH'
#!/bin/bash
if test "$1" = adapt; then
    input=$(cat)
    if grep -q 8082 <<<"$input"; then echo 'Error: port not accepted' >&2; exit 1; fi
    exec /usr/bin/caddy.real "$@" <<<"$input"
fi
exec /usr/bin/caddy.real "$@"
SH
chmod 755 /usr/bin/caddy
sha256sum "$file" >sum
plan 1
has 'port not accepted' plan.json
fails apply rejected caddy --now
has 'policy does not allow' failure
sha256sum -c sum
proxied 8081
pid | diff before -
test ! -e caddy
mv /usr/bin/caddy.real /usr/bin/caddy

echo '== written file, failed reload'
occupy 8082
plan 1
fails apply blocked caddy --now
has '"effect":"partial"' failure
has '"done":\["/etc/caddy/Caddyfile"\]' failure
has '"left":\["running config"\]' failure
grep -q 8082 "$file"
proxied 8081
pid | diff before -
plan 1
has '"resource":"running config"' plan.json
lacks '"resource":"/etc/caddy/Caddyfile"' plan.json
fails apply still-blocked caddy --now
has '"effect":"not_written"' failure
proxied 8081
systemctl stop occupied-8082

# Edit the file once the attempt has begun, right before its reload.
plan 1
cp -p "$file" saved
mv /usr/bin/caddy /usr/bin/caddy.real
cat >/usr/bin/caddy <<'SH'
#!/bin/bash
if test "$1" = adapt && test -e /var/lib/khnum/attempts/raced.jsonl; then
    sed s/8082/8099/ /root/saved >/etc/caddy/Caddyfile
fi
exec /usr/bin/caddy.real "$@"
SH
chmod 755 /usr/bin/caddy
fails apply raced caddy --now
has '"effect":"not_written","reason":"/etc/caddy/Caddyfile changed after it was checked"' failure
grep -q 8099 "$file"
closed 8099
proxied 8081
mv /usr/bin/caddy.real /usr/bin/caddy
cp -p saved "$file"

plan 1
apply retried caddy --now
has '"effect":"written"' result
has '"done":\["running config"\]' result
proxied 8082
closed 8081
pid | diff before -

echo '== somebody else repeats the failed reload'
declare_proxy "$old" 8083
occupy 8083
plan 1
fails apply blocked-again caddy --now
plan 1
cp plan.json reviewed.json
systemctl stop occupied-8083
systemctl reload caddy
cp reviewed.json plan.json
fails apply late caddy --now
has 'nothing to change' failure
plan 0
proxied 8083
declare_proxy "$old" 8084
plan 1
apply after-reload caddy --now
has '"effect":"written"' result
proxied 8084
closed 8083
pid | diff before -

echo '== another version together with another port'
declare_proxy "$new" 8085
plan 1
has 'replace the installed version with' plan.json
fails apply upgrade-waits caddy
apply upgrade caddy --now
has '"effect":"written"' result
has '"done":\["package caddy","hold caddy","/etc/caddy/Caddyfile","running config"\]' result
test "$(dpkg-query -W -f '${Version} ${db:Status-Want}' caddy)" = "$new hold"
proxied 8085
closed 8084
if pid | diff before - >/dev/null; then echo 'still the old process'; exit 1; fi
plan 0
declare_proxy "$old" 8085
plan 1
has 'it is a downgrade' plan.json
fails apply downgrade caddy --now

echo '== a stopped proxy'
declare_proxy "$new" 8085
systemctl stop caddy
plan 1
has '"target":"unit caddy.service".*"decision":"drift"' plan.json
fails apply stopped caddy --now
systemctl start caddy
plan 0
echo LAB-PASSED
GUEST
chmod 755 data
chmod 644 data/check
genisoimage -quiet -rock -joliet -volid cidata -output seed.img seed
genisoimage -quiet -rock -joliet -volid LAB -output data.img data
timeout 300 qemu-system-x86_64 -accel kvm -m 1536 -smp 2 -nic user,restrict=on -nographic -no-reboot \
    -drive "file=$image,format=qcow2,if=virtio,snapshot=on" \
    -drive file=seed.img,format=raw,if=virtio,readonly=on \
    -drive file=data.img,format=raw,if=virtio,readonly=on \
    -drive file=drive,format=raw,if=none,id=nvme -device nvme,drive=nvme,serial=lab >console 2>&1 || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
grep -E 'LAB-|^\{|^==|^not applied' console || true
grep -q '^LAB-PASSED' console || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
