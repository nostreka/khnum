#!/bin/bash
# Run from the repository root with an Ubuntu Noble amd64 cloud image.
# Everything, including the SSH connections, stays inside the disposable guest.
set -eu
umask 022
image=$(realpath "$1")
lab=$(mktemp -d)
trap 'rm -rf "$lab"' EXIT
mkdir "$lab/seed" "$lab/data"
CGO_ENABLED=0 go build -o "$lab/data/khnum" .
cd "$lab"
printf 'instance-id: apply-test\nlocal-hostname: lab-01\n' >seed/meta-data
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
cd /root
test "$(hostname)" = lab-01
cp /lab/khnum /usr/local/bin/khnum
file=/var/lib/khnum/test-file
declare_content() {
    cat >desired.yaml <<YAML
version: 1
machines:
  lab-01:
    roles:
      test_file:
        content: $1
YAML
}
plan() {
    basis=
    test ! -e /var/lib/khnum/basis.yaml || basis='--basis /var/lib/khnum/basis.yaml'
    khnum plan $basis desired.yaml >plan.json || test "$?" = 1
    cat plan.json
    scope=$(python3 -c 'import json; print(json.load(open("plan.json"))["policy"][0]["scope"])')
}
apply() { khnum apply --id "$1" --role test_file --accept "$scope" desired.yaml; }
fails() { if "$@" >failure 2>&1; then cat failure; exit 1; fi; cat failure; }
status() { khnum attempt "$1" >status || test "$?" = 1; cat status; grep -q "$2" status; }
content() { test "$(cat "$file")" = "$1"; }

mkdir -p -m 700 .ssh
ssh-keygen -q -t ed25519 -N '' -f .ssh/id_ed25519
cp .ssh/id_ed25519.pub .ssh/authorized_keys
systemctl start ssh
# Hold the attempt at the system call that changes the file, then cut SSH.
stall() {
    ssh -o StrictHostKeyChecking=accept-new root@127.0.0.1 "strace -f -qq -o /dev/null -e trace=$2 \
        -e inject=$2:$3=10000000:when=1 khnum apply --id $1 --actor panel --role test_file --accept $scope desired.yaml" &
    client=$!
    for i in {1..100}; do
        ! grep -q '"state":"writing"' "/var/lib/khnum/attempts/$1.jsonl" 2>/dev/null || break
        sleep 0.1
    done
    grep -q '"state":"writing"' "/var/lib/khnum/attempts/$1.jsonl"
    sleep 1
    kill -9 "$client"
    wait "$client" || true
    sleep 1
}

# The tracer would otherwise hold the dead process, and its lock, until the delay ends.
crash() {
    pkill -KILL -x khnum
    pkill -KILL -x strace
    for i in {1..50}; do pgrep -x khnum >/dev/null || return 0; sleep 0.1; done
    return 1
}

echo '== killed before creating the file, then somebody else creates the same one'
declare_content first
plan
stall foreign linkat delay_enter
crash
test ! -e "$file"
echo first >"$file"
status foreign '"effect":"unknown"'
test ! -e /var/lib/khnum/basis.yaml
khnum plan desired.yaml >plan.json
grep -q '"decision":"adoption_required"' plan.json
rm "$file"

echo '== the panel works over SSH, its connection drops, the CLI cannot write beside it'
declare_content first
plan
stall panel-1 linkat delay_enter
test ! -e "$file"
status panel-1 '"state":"running"'
fails apply cli-1
grep -q 'another operation is running' failure
pkill -HUP -x khnum
for i in {1..30}; do khnum attempt panel-1 | grep -q finished && break; sleep 1; done
status panel-1 '"effect":"written"'
grep -q '"actor":"panel"' status
content first
status cli-1 not_found

echo '== the same request delivered again'
fails apply panel-1
grep -q 'already exists' failure

echo '== killed before the write'
declare_content second
plan
stall before renameat delay_enter
crash
content first
fails apply retry-1
grep -q 'no established result' failure
content first
status before '"effect":"not_written"'
content first

echo '== killed after the write'
plan
stall after renameat delay_exit
crash
content second
fails apply retry-2
grep -q 'no established result' failure
status after '"effect":"written"'
plan_result=0
khnum plan --basis /var/lib/khnum/basis.yaml desired.yaml >plan.json || plan_result=$?
test "$plan_result" = 0

echo '== edit after acceptance'
declare_content third
plan
echo 'manual fix' >"$file"
fails apply edited
grep -q 'run plan again' failure
content 'manual fix'
echo second >"$file"

echo '== another installation under the same name'
plan
cp /etc/machine-id machine-id
tr 0-9a-f 1-9a-f0 <machine-id >/etc/machine-id
fails apply replaced
grep -q 'run plan again' failure
content second
cat machine-id >/etc/machine-id

echo '== the accepted scope still applies on the original machine'
apply final
content third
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
