#!/bin/bash
# Run from the repository root with an Ubuntu Noble amd64 cloud image, the
# smartmontools .deb from Noble, the official Caddy .deb and the etcd-server .deb
# from Noble. Only the disposable guest installs packages.
set -eu
umask 022
image=$(realpath "$1")
lab=$(mktemp -d)
trap 'rm -rf "$lab"' EXIT
mkdir "$lab/seed" "$lab/data"
CGO_ENABLED=0 go build -o "$lab/data/khnum" .
cp "$2" "$lab/data/smartmontools.deb"
cp "$3" "$lab/data/caddy.deb"
cp "$4" "$lab/data/etcd-server.deb"
cp examples/khnum-follow.* "$lab/data/"
cd "$lab"
truncate -s 64M drive
printf 'instance-id: follow-test\nlocal-hostname: lab-01\n' >seed/meta-data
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
install -m 644 /lab/caddy.deb /lab/smartmontools.deb /lab/etcd-server.deb /srv/repo/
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


# The panel's user owns the repository. Root only reads it.
useradd --create-home panel
install -d -o panel -g panel /srv/git
as_panel() { (cd /home/panel && umask 022 && runuser -u panel -- "$@"); }
repo=/srv/git/machines.git
as_panel git init -q --bare -b main $repo
as_panel git clone -q $repo /home/panel/work 2>/dev/null
as_panel git -C /home/panel/work config user.name Ann
as_panel git -C /home/panel/work config user.email ann@example.org
work=/home/panel/work/machines.yaml

# declare_all CONTENT ARRAYS [CADDY-PORT ETCD-PORT]
declare_all() {
    cat >desired.yaml <<YAML
version: 1
machines:
  lab-01:
    roles:
      test_file:
        content: $1
      disk_health:
        arrays: [$2]
        drives: [/dev/nvme0n1]
YAML
    test -z "${3-}" || cat >>desired.yaml <<YAML
      caddy:
        routes:
          - listen: 127.0.0.1:$3
            upstream: 127.0.0.1:9000
      etcd: {port: $4}
YAML
}
push() {
    as_panel git -C /home/panel/work pull -q --ff-only origin main 2>/dev/null || true
    install -o panel -g panel -m 644 desired.yaml $work
    as_panel git -C /home/panel/work add .
    as_panel git -C /home/panel/work commit -q -m "$1"
    as_panel git -C /home/panel/work push -q origin HEAD:main
}
tip() { as_panel git --git-dir=$repo rev-parse main; }
cat >look.py <<'PY'
import json, sys
status = json.load(open("/var/lib/khnum/follow.json"))
revision, want = sys.argv[1], dict(x.split("=") for x in sys.argv[2:])
have = {r["role"]: r["state"] + "/" + r.get("health", "") for r in status["roles"] or []}
sys.exit(status.get("revision") != revision or "problem" in status or have != want)
PY
# settled ROLE=STATE/HEALTH... waits until the units have taken up the branch.
settled() {
    for i in {1..100}; do
        if python3 look.py "$(tip)" "$@" 2>/dev/null; then cat /var/lib/khnum/follow.json; echo; return; fi
        sleep 0.2
    done
    cat /var/lib/khnum/follow.json; systemctl status --no-pager khnum-follow.service; exit 1
}
idle() { for i in {1..100}; do test "$(systemctl is-active khnum-follow.service)" != activating && return; sleep 0.1; done; exit 1; }
attempts() { find /var/lib/khnum/attempts -name '*.jsonl' | wc -l; }
since() { python3 -c 'import json, sys; print([(r["since"], r["scope"]) for r in json.load(open("/var/lib/khnum/follow.json"))["roles"] if r["role"] == sys.argv[1]])' "$1"; }
has() { grep -q -- "$1" "$2" || { echo "missing $1 in $2"; exit 1; }; }
lacks() { ! grep -q -- "$1" "$2" || { echo "unexpected $1 in $2"; exit 1; }; }
proxied() { curl -fsS "http://127.0.0.1:$1/" | grep -q '"smart": "ok"'; }
closed() { result=0; curl -sS "http://127.0.0.1:$1/" 2>/dev/null || result=$?; test "$result" = 7; }
file=/var/lib/khnum/test-file

echo '== a push from an editor reaches a clean machine'
declare_all first md0
push 'First declaration'
install -m 644 /lab/khnum-follow.service /lab/khnum-follow.path /lab/khnum-follow.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now khnum-follow.path khnum-follow.timer
settled test_file=in_place/ disk_health=in_place/ok
grep -qx first $file
declare_all second md0
push 'Second content'
settled test_file=in_place/ disk_health=in_place/ok
grep -qx second $file

echo '== a save in the panel reaches the machine'
cat >/home/panel/panel.json <<JSON
{"scopes":[{"id":"s","name":"S","checks":[]}],"checks":[],"declaration":{"repository":"$repo","branch":"main","path":"machines.yaml"}}
JSON
chown panel /home/panel/panel.json
systemd-run --quiet --unit=panel --uid=panel --working-directory=/home/panel khnum serve -config panel.json -db panel.db -token-file token
for i in {1..50}; do test ! -s /home/panel/token || break; sleep 0.1; done
cat >panel.py <<'PY'
import json, sys, urllib.request
token = open("/home/panel/token").read().strip()
def call(body=None):
    request = urllib.request.Request("http://127.0.0.1:8090/api/declaration", json.dumps(body).encode() if body else None, {"Authorization": "Bearer " + token, "Content-Type": "application/json"})
    return json.load(urllib.request.urlopen(request))
view = call()
if sys.argv[1] == "save":
    edit = dict(view["machines"][0], base=view["revision"])
    edit["disk_health"]["arrays"] = []
    preview = call(edit)
    print(call(dict(edit, save_on=preview["revision"])))
else:
    print(json.dumps(view["followed"]))
    assert view["followed"]["revision"] == view["revision"] or sys.argv[1] == "old", view
    assert "repository" not in view["followed"]
PY
python3 panel.py save
settled test_file=in_place/ disk_health=in_place/ok
has '"arrays":\[\]' /etc/khnum/disk-health.json
python3 panel.py show

echo '== repeated events'
count=$(attempts)
stat -c '%i %Y' $file /etc/khnum/disk-health.json >before
for i in {1..8}; do systemctl start khnum-follow.service; done
stat -c '%i %Y' $file /etc/khnum/disk-health.json | cmp - before
test "$(attempts)" = "$count"

echo '== missed events'
systemctl stop khnum-follow.path khnum-follow.timer
idle
declare_all third ''; push 'Missed'; older=$(tip)
declare_all fourth ''; push 'Missed too'
grep -qx second $file
systemctl start khnum-follow.timer khnum-follow.path
settled test_file=in_place/ disk_health=in_place/ok
grep -qx fourth $file
test "$(attempts)" = $((count + 1))

echo '== a disruptive change waits, the service keeps working'
declare_all fourth '' 8080 2379; push 'Add a proxy and etcd'
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
proxied 8080
declare_all fifth '' 8081 2381; push 'Move both'
settled test_file=in_place/ disk_health=in_place/ok caddy=waiting/ok etcd=waiting/ok
grep -qx fifth $file
proxied 8080
closed 8081
since caddy >asked
echo '# a comment' >>desired.yaml; push 'Comment'
settled test_file=in_place/ disk_health=in_place/ok caddy=waiting/ok etcd=waiting/ok
since caddy | cmp - asked
has 'GET http://127.0.0.1:2379/health' /var/lib/khnum/follow.json
idle
for role in caddy etcd; do
    scope=$(python3 -c 'import json, sys; print([r["scope"] for r in json.load(open("/var/lib/khnum/follow.json"))["roles"] if r["role"] == sys.argv[1]][0])' $role)
    khnum apply --id by-hand-$role --role $role --accept "$scope" --now desired.yaml | tee result
    lacks '"problems"' result
done
has 'GET http://127.0.0.1:2381/health' result
systemctl start khnum-follow.service
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
proxied 8081

echo '== one approval outside the window, then a window for the other role'
declare_all fifth '' 8082 2382; push 'Move again'
settled test_file=in_place/ disk_health=in_place/ok caddy=waiting/ok etcd=waiting/ok
idle
python3 - <<'SCHEDULE'
import datetime, json
now = datetime.datetime.now(datetime.timezone.utc)
status = json.load(open("/var/lib/khnum/follow.json"))
scope = next(r["scope"] for r in status["roles"] if r["role"] == "caddy")
period = {"from": (now - datetime.timedelta(minutes=1)).isoformat(), "until": (now + datetime.timedelta(minutes=5)).isoformat()}
decision = dict(period, action="apply_now", actor="operator", grant="v1", id="move-caddy", revision=status["revision"])
json.dump({"machine":"lab-01", "approvers":{"operator":"v1"}, "decisions":{scope:decision}}, open("now.json","w"))
json.dump({"machine":"lab-01", "windows":[period]}, open("window.json","w"))
SCHEDULE
khnum follow --repository "$repo" --path machines.yaml --schedule now.json || test "$?" = 1
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=waiting/ok
proxied 8082
closed 8081
has 'GET http://127.0.0.1:2381/health' /var/lib/khnum/follow.json
khnum follow --repository "$repo" --path machines.yaml --schedule window.json
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
has 'GET http://127.0.0.1:2382/health' /var/lib/khnum/follow.json

echo '== a local edit stays, an independent role goes on'
echo '{"arrays":["md0"],"drives":[]}' >/etc/khnum/disk-health.json
declare_all sixth md0 8082 2382; push 'Change both'
settled test_file=in_place/ disk_health=blocked/ok caddy=in_place/ok etcd=in_place/ok
has '/etc/khnum/disk-health.json: drift' /var/lib/khnum/follow.json
has '"drives":\[\]' /etc/khnum/disk-health.json
grep -qx sixth $file

echo '== a draft with the same value does not decide to keep the edit'
sed -e 's|drives: .*|drives: []|' -e 's|content: .*|content: draft|' desired.yaml >draft.yaml
cp /var/lib/khnum/basis.yaml basis-before
khnum apply --id refused --role disk_health --accept sha256:0 draft.yaml && exit 1
cmp basis-before /var/lib/khnum/basis.yaml
khnum plan --basis /var/lib/khnum/basis.yaml draft.yaml >draft.json || test "$?" = 1
scope=$(python3 -c 'import json; print([p["scope"] for p in json.load(open("draft.json"))["policy"] if p["role"] == "test_file"][0])')
khnum apply --id other-role --role test_file --accept "$scope" draft.yaml
systemctl start khnum-follow.service
settled test_file=in_place/ disk_health=blocked/ok caddy=in_place/ok etcd=in_place/ok
has '"drives":\[\]' /etc/khnum/disk-health.json
grep -qx sixth $file

echo '== Git accepts the edit and later changes build on it'
devices=/etc/khnum/disk-health.json
sed -i 's|drives: .*|drives: []|' desired.yaml; push 'Accept the edit'
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
declare_all sixth md0 8082 2382; push 'Check the drive again'
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
has nvme0n1 $devices

echo '== reconcile keeps an older edit until somebody decides, then undoes new ones'
systemctl stop khnum-follow.path khnum-follow.timer
idle
with_policy() { khnum follow --repository "$repo" --path machines.yaml --policy policy.json "$@" >/dev/null || test "$?" = 1; }
edit() { echo '{"arrays":["md0"],"drives":[]}' >$devices; }
caddyfile=/etc/caddy/Caddyfile
# A deletion is settled by removing the entry, since there is no value to adopt.
rm $file
echo '{"machine":"lab-01","drift":{"'$file'":"reconcile"}}' >policy.json
with_policy
settled test_file=blocked/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
test ! -e $file
python3 - $file <<'PY'
import sys, yaml
path = "/var/lib/khnum/basis.yaml"
basis = [x for x in yaml.safe_load(open(path)) if x["target"] != sys.argv[1]]
yaml.safe_dump(basis, open(path, "w"))
PY
with_policy
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
grep -qx sixth $file
edit
cat >policy.json <<JSON
{"machine":"lab-01","drift":{"$devices":"reconcile","/usr/local/libexec/khnum-disk-health":"reconcile","$caddyfile":"reconcile","running config":"reconcile"}}
JSON
cp policy.json reconcile.json
with_policy
settled test_file=in_place/ disk_health=blocked/ok caddy=in_place/ok etcd=in_place/ok
lacks nvme0n1 $devices
python3 - $devices <<'PY'
import json, subprocess, sys, yaml
path = "/var/lib/khnum/basis.yaml"
plan = json.loads(subprocess.run(["khnum", "plan", "--basis", path, "desired.yaml"], stdout=subprocess.PIPE).stdout)
live = next(x["live"] for x in plan["observe"] if x["target"] == sys.argv[1])
basis = [x for x in yaml.safe_load(open(path)) if x["target"] != sys.argv[1]]
basis.append({"machine": "lab-01", "role": "disk_health", "target": sys.argv[1], "adopt": live})
yaml.safe_dump(basis, open(path, "w"))
PY
for i in 1 2 3; do
    with_policy
    settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
    has nvme0n1 $devices
    edit
done

echo '== undoing a disruptive edit waits for the window'
echo '# fix' >>$caddyfile
with_policy
settled test_file=in_place/ disk_health=in_place/ok caddy=waiting/ok etcd=in_place/ok
has '# fix' $caddyfile
with_policy --schedule window.json
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
lacks '# fix' $caddyfile
curl -fsS -X PATCH -H 'Content-Type: application/json' -d '["127.0.0.1:8083"]' http://127.0.0.1:2019/config/apps/http/servers/srv0/listen
proxied 8083
with_policy
settled test_file=in_place/ disk_health=in_place/ok caddy=waiting/ok etcd=in_place/ok
with_policy --schedule window.json
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
proxied 8082
closed 8083

echo '== a reload for another unit or role does not load an ignored unit'
units=/etc/systemd/system
socket=khnum-disk-health.socket
cat >policy.json <<JSON
{"machine":"lab-01","drift":{"$units/$socket":"ignore","unit $socket":"ignore","$units/khnum-disk-health@.service":"reconcile","unit caddy.service":"reconcile"}}
JSON
with_policy
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
systemctl disable caddy.service # reloads systemd, so before the edit
cp -p $units/$socket socket-before
sed -i 's/^Description=.*/Description=mine/' $units/$socket
chmod 600 $units/khnum-disk-health@.service
with_policy
settled test_file=in_place/ disk_health=blocked/ok caddy=blocked/ok etcd=in_place/ok
has "$socket: loads_ignored" /var/lib/khnum/follow.json
test "$(systemctl show --value -p NeedDaemonReload $socket)" = yes
test "$(systemctl show --value -p Description $socket)" != mine
test "$(stat -c %a $units/khnum-disk-health@.service)" = 600
# Once the administrator loads the edit, the other changes go on.
systemctl daemon-reload
with_policy
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok
test "$(systemctl show --value -p Description $socket)" = mine
test "$(stat -c %a $units/khnum-disk-health@.service)" = 644
systemctl is-enabled caddy.service
cp -p socket-before $units/$socket
systemctl daemon-reload
echo '== ignoring any single resource of a matching machine blocks nothing'
khnum plan --basis /var/lib/khnum/basis.yaml desired.yaml >plan.json || test "$?" = 1
python3 -c 'import json; print("\n".join(x["target"] for x in json.load(open("plan.json"))["observe"]))' >targets
test "$(wc -l <targets)" -ge 15
while read -r target; do
    echo "== ignoring $target"
    echo "{\"machine\":\"lab-01\",\"drift\":{\"$target\":\"ignore\"}}" >policy.json
    with_policy </dev/null
    settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok >/dev/null
    has 'GET http://127.0.0.1:2382/health' /var/lib/khnum/follow.json
done <targets

echo '== an ignored etcd unit still has a managed listener'
echo '{"machine":"lab-01","drift":{"unit etcd.service":"ignore"}}' >policy.json
sed 's/etcd: {port: 2382}/etcd: {port: 2383}/' desired.yaml >draft.yaml
ask() { khnum plan --basis /var/lib/khnum/basis.yaml --policy policy.json "$1" >plan.json || test "$?" = 1; }
ask draft.yaml
has '"target":"listener etcd","base":"127.0.0.1:2382","live":"127.0.0.1:2382","desired":"127.0.0.1:2383"' plan.json
has 'listener etcd: affects_ignored' plan.json
systemctl stop etcd
ask desired.yaml
has '"target":"listener etcd","base":"127.0.0.1:2382","live":"absent"' plan.json
lacks 'port unavailable' plan.json
systemctl start etcd

# The policies above ended reconcile for the other files. Start it again.
cp reconcile.json policy.json
with_policy
settled test_file=in_place/ disk_health=in_place/ok caddy=in_place/ok etcd=in_place/ok

echo '== ignore leaves a resource alone, also when another step would touch it'
cat >policy.json <<JSON
{"machine":"lab-01","drift":{"$devices":"ignore","/usr/local/libexec/khnum-disk-health":"reconcile","$caddyfile":"ignore"}}
JSON
edit
chmod 700 /usr/local/libexec/khnum-disk-health
echo '# mine' >>$caddyfile
declare_all seventh '' 8085 2382; push 'Change what is ignored too'
with_policy --schedule window.json
settled test_file=in_place/ disk_health=in_place/ok caddy=blocked/ok etcd=in_place/ok
grep -qx seventh $file
test "$(stat -c %a /usr/local/libexec/khnum-disk-health)" = 755
lacks nvme0n1 $devices
has md0 $devices
has '# mine' $caddyfile
has 'running config: affects_ignored' /var/lib/khnum/follow.json
curl -fsS http://127.0.0.1:8082/ | grep '"raid": "ok"'
closed 8085

echo '== a later policy does not undo edits made while ignored'
for policy in '{"machine":"lab-01"}' "$(cat reconcile.json)"; do
    echo "$policy" >policy.json
    with_policy --schedule window.json
    settled test_file=in_place/ disk_health=blocked/ok caddy=blocked/ok etcd=in_place/ok
    has md0 $devices
    has '# mine' $caddyfile
done
systemctl start khnum-follow.path khnum-follow.timer

echo '== an older branch does not take the machine back'
as_panel git --git-dir=$repo update-ref refs/heads/main "$older"
for i in {1..50}; do ! grep -q 'does not continue' /var/lib/khnum/follow.json || break; sleep 0.2; done
has 'does not continue' /var/lib/khnum/follow.json
grep -qx seventh $file
python3 panel.py old
echo LAB-PASSED
GUEST
chmod 755 data
chmod 644 data/check
genisoimage -quiet -rock -joliet -volid cidata -output seed.img seed
genisoimage -quiet -rock -joliet -volid LAB -output data.img data
timeout 180 qemu-system-x86_64 -accel kvm -m 1536 -smp 2 -nic user,restrict=on -nographic -no-reboot \
    -drive "file=$image,format=qcow2,if=virtio,snapshot=on" \
    -drive file=seed.img,format=raw,if=virtio,readonly=on \
    -drive file=data.img,format=raw,if=virtio,readonly=on \
    -drive file=drive,format=raw,if=none,id=nvme -device nvme,drive=nvme,serial=lab >console 2>&1 || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
grep -E 'LAB-|^\{|^==|^not applied' console || true
grep -q '^LAB-PASSED' console || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
