#!/bin/bash
# Run from the repository root with an Ubuntu Noble amd64 cloud image and the
# smartmontools .deb from Noble. Only the disposable guest installs packages.
set -eu
umask 022
image=$(realpath "$1")
lab=$(mktemp -d)
trap 'rm -rf "$lab"' EXIT
mkdir "$lab/seed" "$lab/data"
CGO_ENABLED=0 go build -o "$lab/data/khnum" .
cp "$2" "$lab/data/smartmontools.deb"
cd "$lab"
truncate -s 64M drive
printf 'instance-id: disk-health-test\nlocal-hostname: lab-01\n' >seed/meta-data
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

# A local package source, since the guest has no network.
mkdir -m 755 /srv/repo
install -m 644 /lab/smartmontools.deb /srv/repo/
(
    cd /srv/repo
    dpkg-deb -f smartmontools.deb
    printf 'Filename: ./smartmontools.deb\nSize: %s\nSHA256: %s\n' "$(stat -c %s smartmontools.deb)" "$(sha256sum smartmontools.deb | cut -d ' ' -f 1)"
) >/srv/repo/Packages
chmod 644 /srv/repo/Packages
rm -rf /etc/apt/sources.list.d/* /etc/apt/sources.list
echo 'deb [trusted=yes] file:/srv/repo ./' >/etc/apt/sources.list
chmod 644 /etc/apt/sources.list

for i in 0 1; do
    truncate -s 64M "member$i"
    losetup "/dev/loop10$i" "member$i" 2>/dev/null || { mknod "/dev/loop10$i" b 7 "10$i"; losetup "/dev/loop10$i" "member$i"; }
done
mdadm --create /dev/md0 --run --level=1 --raid-devices=2 --metadata=1.2 /dev/loop100 /dev/loop101
mdadm --wait /dev/md0 || true

declare_drives() {
    cat >desired.yaml <<YAML
version: 1
machines:
  lab-01:
    roles:
      disk_health:
        arrays: [md0]
        drives: [$1]
YAML
}
basis=/var/lib/khnum/basis.yaml
probe=/usr/local/libexec/khnum-disk-health
units=/etc/systemd/system
plan() {
    args=
    test ! -e "$basis" || args="--basis $basis"
    result=0
    khnum plan $args desired.yaml >plan.json || result=$?
    cat plan.json
    test "$result" = "$1"
    scope=$(python3 -c 'import json; print(next((p["scope"] for p in json.load(open("plan.json"))["policy"]), "none"))')
}
apply() { khnum apply --id "$1" --role disk_health --accept "$scope" desired.yaml | tee result; }
fails() { if "$@" >failure 2>&1; then cat failure; exit 1; fi; cat failure; }
has() { grep -q -- "$1" "$2" || { echo "missing $1 in $2"; exit 1; }; }
ask() { curl -fsS http://127.0.0.1:9000/; }
activation() { systemctl show khnum-disk-health.socket -p InvocationID -p ActiveEnterTimestampMonotonic; }
# Acknowledge the live value of every target that drifted.
adopt() {
    python3 - "$basis" <<'PY'
import json, sys, yaml
plan = json.load(open("plan.json"))
live = {t["target"]: t["live"] for t in plan["observe"] if t["decision"] == "drift"}
entries = yaml.safe_load(open(sys.argv[1]))
for e in entries:
    if e["target"] in live:
        del e["applied"]
        e["adopt"] = live[e["target"]]
yaml.safe_dump(entries, open(sys.argv[1], "w"))
PY
}

echo '== no package source yet'
test ! -e /usr/local/libexec
declare_drives /dev/nvme0n1
plan 1
has 'package lists may need an update' plan.json
fails apply unresolved
has 'policy does not allow' failure
test ! -e /usr/local/libexec
apt-get -qq update

echo '== clean machine without /usr/local/libexec'
test ! -e /usr/local/libexec
plan 1
has '"risk":"routine","requires_approval":false,"requires_window":false}' plan.json
has '"resource":"/usr/local/libexec/khnum-disk-health directory","actual":"absent"' plan.json
test ! -e /usr/local/libexec
apply install
has '"effect":"written"' result
has '"source":"raid","value":"ok"' result
has '"source":"smart","value":"ok"' result
dpkg-query -W smartmontools
test "$(stat -c '%U:%G %a' /usr/local/libexec)" = 'root:root 755'
test "$(stat -c '%U:%G %a' "$probe")" = 'root:root 755'
for file in /etc/khnum/disk-health.json "$units"/khnum-disk-health.socket "$units"/khnum-disk-health@.service; do
    test "$(stat -c '%U:%G %a' "$file")" = 'root:root 644'
done
systemctl is-enabled khnum-disk-health.socket
ask
ask | grep -q '{"raid": "ok", "smart": "ok"}'

echo '== the same declaration again'
activation >before
plan 0
has '"changes":\[\]' plan.json
fails apply again
has 'nothing to change' failure
activation | diff before -

echo '== permissions changed by somebody else'
chmod 0777 "$probe"
chmod 0600 "$units"/khnum-disk-health.socket
plan 1
has '"decision":"drift"' plan.json
has 'disk probe is missing or unsafe to activate' plan.json
fails apply refused
test "$(stat -c %a "$probe")" = 777
adopt
plan 1
apply permissions
has '"effect":"written"' result
has '"done":\["/usr/local/libexec/khnum-disk-health","/etc/systemd/system/khnum-disk-health.socket","unit khnum-disk-health.socket"\]' result
test "$(stat -c %a "$probe")" = 755
test "$(stat -c %a "$units"/khnum-disk-health.socket)" = 644
plan 0
activation | diff before -

echo '== a new device list needs no restart'
declare_drives ''
plan 1
apply devices
has '"done":\["/etc/khnum/disk-health.json"\]' result
ask | grep -q '^{"raid": "ok"}$'
declare_drives /dev/nvme0n1
plan 1
apply devices-back
plan 0
activation | diff before -

echo '== degraded array on a correct installation'
mdadm /dev/md0 --fail /dev/loop101
plan 1
has '"changes":\[\]' plan.json
has '"missing_checks":\[\]' plan.json
has '"problems":\["raid: md0 degraded"\]' plan.json
fails apply degraded
has 'nothing to change' failure
activation | diff before -
declare_drives ''
plan 1
apply while-degraded
has '"effect":"written"' result
has '"problems":\["raid: md0 degraded"\]' result
declare_drives /dev/nvme0n1

echo '== killed while the package is being installed'
systemctl disable --now khnum-disk-health.socket
rm -rf "$units"/khnum-disk-health* /usr/local/libexec /etc/khnum/disk-health.json "$basis"
systemctl daemon-reload
apt-get -qq purge -y smartmontools >/dev/null
echo 'DPkg::Pre-Invoke {"touch /root/installing; sleep 4";};' >/etc/apt/apt.conf.d/99slow
plan 1
khnum apply --id killed --role disk_health --accept "$scope" desired.yaml &
client=$!
for i in {1..100}; do test ! -e installing || break; sleep 0.1; done
test -e installing
kill -KILL "$client"
wait "$client" || true
fails khnum attempt killed
has '"state":"running"' failure
fails apply beside
has 'another operation is running' failure
for i in {1..60}; do khnum attempt killed >status || true; ! grep -q '"state":"running"' status || { sleep 0.5; continue; }; break; done
cat status
has '"effect":"partial"' status
has '"done":\["package smartmontools"\]' status
test ! -e /usr/local/libexec
plan 1
apply continued
has '"effect":"written"' result
if grep -q 'package smartmontools' result; then exit 1; fi

echo '== stopped between the unit files and their activation'
systemctl disable --now khnum-disk-health.socket
rm "$units"/khnum-disk-health*
systemctl daemon-reload
python3 - "$basis" <<'PY'
import sys, yaml
entries = [e for e in yaml.safe_load(open(sys.argv[1])) if "khnum-disk-health." not in e["target"] and "khnum-disk-health@" not in e["target"]]
yaml.safe_dump(entries, open(sys.argv[1], "w"))
PY
systemd-run --unit=occupied python3 -m http.server 9000 --bind 127.0.0.1 --directory /srv
for i in {1..50}; do ! curl -fsI http://127.0.0.1:9000/ >/dev/null 2>&1 || break; sleep 0.1; done
plan 1
fails apply occupied
has '"effect":"unknown"' failure
has 'systemctl: exit status 1' failure
systemctl stop occupied
plan 1
apply activated
has '"effect":"written"' result
plan 1
has '"changes":\[\]' plan.json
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
