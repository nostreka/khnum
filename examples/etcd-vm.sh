#!/bin/bash
# Run with the Ubuntu Noble amd64 cloud image and Noble's etcd-server .deb.
set -eu
umask 022
image=$(realpath "$1")
lab=$(mktemp -d)
trap 'rm -rf "$lab"' EXIT
mkdir "$lab/seed" "$lab/data"
CGO_ENABLED=0 go build -o "$lab/data/khnum" .
cp "$2" "$lab/data/etcd-server.deb"
cd "$lab"
printf 'instance-id: etcd-test\nlocal-hostname: lab-01\n' >seed/meta-data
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

mkdir -m 755 /srv/repo
install -m 644 /lab/etcd-server.deb /srv/repo/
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

apt-get -qq update
declare_port() {
    cat >desired.yaml <<YAML
version: 1
machines:
  lab-01:
    roles:
      etcd: {port: $1}
YAML
}
basis=/var/lib/khnum/basis.yaml
file=/etc/default/etcd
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

pid() { systemctl show -p MainPID --value etcd.service; }
check() {
    printf 'ETCD_LISTEN_CLIENT_URLS=http://127.0.0.1:%s\nETCD_ADVERTISE_CLIENT_URLS=http://127.0.0.1:%s\n' "$1" "$1" | diff - "$file"
    test "$(stat -c '%u:%g %a' "$file")" = '0:0 644'
    curl -fsS "http://127.0.0.1:$1/health" | python3 -c 'import json,sys; assert json.load(sys.stdin)["health"]=="true"'
    plan 0
    has '"value":"health=true"' plan.json
}
echo '== install'
declare_port 12379
plan 1
apply install etcd
has '"value":"health=true"' result
check 12379
curl -fsS http://127.0.0.1:12379/v3/kv/put -d '{"key":"aw==","value":"dg=="}'

echo '== repeat'
pid >before
stat -c '%i %y' "$file" >stamp
fails apply repeat etcd
has 'nothing to change' failure
check 12379
pid | diff before -
stat -c '%i %y' "$file" | diff stamp -

echo '== existing installation without Khnum state'
mv "$basis" prior
dpkg-deb -x /lab/etcd-server.deb stock
install -m 644 stock/etc/default/etcd "$file"
systemctl restart etcd
curl -fsS http://127.0.0.1:2379/health
pid >before
stat -c '%i %y' "$file" >stamp
declare_port 12380
plan 1
has 'adoption_required' plan.json
fails apply unowned etcd --now
has 'policy does not allow' failure
pid | diff before -
stat -c '%i %y' "$file" | diff stamp -
# Only this isolated fixture has known, independently verified live values.
python3 - "$basis" <<'PYTHON'
import hashlib,json,sys
expected = {
    "/etc/default/etcd": "0:0 0644 sha256:"+hashlib.sha256(open("/etc/default/etcd","rb").read()).hexdigest(),
    "package etcd-server": "installed",
    "unit etcd.service": "loaded current enabled active",
    "listener etcd": "127.0.0.1:2379",
}
assert {x["target"]: x["live"] for x in json.load(open("plan.json"))["observe"]} == expected
json.dump([dict(machine="lab-01",role="etcd",target=k,adopt=v) for k,v in expected.items()],open(sys.argv[1],"w"))
PYTHON
plan 1
fails apply waits etcd
has 'pass --now' failure
cp -p "$file" saved
echo '# local edit' >>"$file"
plan 1
has 'adoption_mismatch' plan.json
fails apply mismatch etcd --now
tail -1 "$file" | grep -qx '# local edit'
cp -p saved "$file"

echo '== occupied port'
systemd-run --unit=busy python3 -m http.server 12380 --bind 127.0.0.1
curl --retry 5 --retry-connrefused -fsS -o /dev/null http://127.0.0.1:12380/
plan 1
has 'port unavailable' plan.json
fails apply busy etcd --now
pid | diff before -
cmp stock/etc/default/etcd "$file"
systemctl stop busy

echo '== change port'
plan 1
apply change etcd --now
has '"value":"health=true"' result
has '"source":"connect 127.0.0.1:2379","value":"closed"' result
check 12380
if pid | diff before - >/dev/null; then exit 1; fi
curl -fsS http://127.0.0.1:12380/v3/kv/range -d '{"key":"aw=="}' | python3 -c 'import json,sys; assert json.load(sys.stdin)["kvs"][0]["value"]=="dg=="'
echo LAB-PASSED
GUEST
chmod 755 data
chmod 644 data/check
genisoimage -quiet -rock -joliet -volid cidata -output seed.img seed
genisoimage -quiet -rock -joliet -volid LAB -output data.img data
timeout 300 qemu-system-x86_64 -accel kvm -m 1536 -smp 2 -nic user,restrict=on -nographic -no-reboot \
    -drive "file=$image,format=qcow2,if=virtio,snapshot=on" \
    -drive file=seed.img,format=raw,if=virtio,readonly=on \
    -drive file=data.img,format=raw,if=virtio,readonly=on >console 2>&1 || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
grep -E 'LAB-|^\{|^==|^not applied' console || true
grep -q '^LAB-PASSED' console || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
