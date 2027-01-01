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
cp examples/khnum-follow.* "$lab/data/"
cd "$lab"
truncate -s 64M drive
printf 'instance-id: agent-test\nlocal-hostname: lab-01\n' >seed/meta-data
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
    printf 'Filename: ./smartmontools.deb\nSize: %s\nSHA256: %s\n\n' "$(stat -c %s smartmontools.deb)" "$(sha256sum smartmontools.deb | cut -d ' ' -f 1)"
) >/srv/repo/Packages
chmod 644 /srv/repo/*
rm -rf /etc/apt/sources.list.d/* /etc/apt/sources.list
echo 'deb [trusted=yes] file:/srv/repo ./' >/etc/apt/sources.list
chmod 644 /etc/apt/sources.list
apt-get -qq update

for i in 0 1; do
    truncate -s 64M "member$i"
    losetup "/dev/loop10$i" "member$i" 2>/dev/null || { mknod "/dev/loop10$i" b 7 "10$i"; losetup "/dev/loop10$i" "member$i"; }
done
mdadm --create /dev/md0 --run --level=1 --raid-devices=2 --metadata=1.2 /dev/loop100 /dev/loop101
mdadm --wait /dev/md0 || true

# The panel's user owns the repository. The agents have other users and only
# know their own token.
useradd --create-home panel
useradd --create-home watcher
useradd --create-home keeper
install -d -o panel -g panel /srv/git
as() { user=$1; shift; (cd "/home/$user" && umask 022 && runuser -u "$user" -- "$@"); }
repo=/srv/git/machines.git
as panel git init -q --bare -b main $repo
as panel git clone -q $repo /home/panel/work 2>/dev/null
as panel git -C /home/panel/work config user.name Ann
as panel git -C /home/panel/work config user.email ann@example.org
cat >desired.yaml <<'YAML'
version: 1
machines:
  lab-01:
    roles:
      disk_health:
        arrays: [] # none yet
        drives: [/dev/nvme0n1]
  lab-02:
    roles:
      disk_health:
        arrays: []
        drives: [/dev/sda]
YAML
install -o panel -g panel -m 644 desired.yaml /home/panel/work/machines.yaml
as panel git -C /home/panel/work add .
as panel git -C /home/panel/work commit -q -m 'First declaration'
as panel git -C /home/panel/work push -q origin HEAD:main
bare() { as panel git -c user.name=Reviewer -c user.email=reviewer@example.org --git-dir=$repo "$@"; }
install -m 644 /lab/khnum-follow.* /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now khnum-follow.path khnum-follow.timer

# The caretaker takes events and is away at first.
cat >/home/panel/receiver.py <<'PY'
import http.server, os
class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        up = os.path.exists("/home/panel/receiver-up")
        with open("/home/panel/taken" if up else "/home/panel/refused", "a") as f: f.write(body + "\n")
        self.send_response(204 if up else 503); self.end_headers()
    def log_message(self, *args): pass
http.server.HTTPServer(("127.0.0.1", 9100), Handler).serve_forever()
PY
echo http://127.0.0.1:9100/events >/home/panel/events-url
for agent in watcher keeper; do
    openssl rand -hex 32 >/home/panel/$agent-token
    install -o $agent -m 400 /home/panel/$agent-token /home/$agent/token
done
cat >/home/panel/panel.json <<JSON
{"scopes":[{"id":"s","name":"S","checks":[]}],"checks":[],
 "declaration":{"repository":"$repo","branch":"main","path":"machines.yaml"},
 "agents":[{"id":"watcher","token_file":"/home/panel/watcher-token"},{"id":"keeper","token_file":"/home/panel/keeper-token","propose":["lab-01"]}],
 "events":{"url_file":"/home/panel/events-url"}}
JSON
chown -R panel /home/panel
systemd-run --quiet --unit=receiver --uid=panel python3 /home/panel/receiver.py
start_panel() { systemd-run --quiet --unit=panel --uid=panel --working-directory=/home/panel khnum serve -config panel.json -db panel.db -token-file owner-token; }
start_panel
until_ok() { for i in {1..150}; do if "$@" >/dev/null 2>&1; then return; fi; sleep 0.2; done; echo "timed out: $*"; "$@"; exit 1; }
until_ok as watcher khnum change show -token-file token
field() { python3 -c 'import json, sys; print(eval(sys.argv[1], {"d": json.load(sys.stdin)}))' "$1"; }
refused() { if "$@" >out 2>&1; then echo "was allowed: $*"; exit 1; fi; grep -q 'HTTP 40[13]' out || { cat out; exit 1; }; }
config=/etc/khnum/disk-health.json
until_ok grep -q '"arrays":\[\]' $config

echo '== an agent that only reads changes nothing'
as watcher khnum change show -token-file token >view
python3 - <<'PY'
import json
view = json.load(open("view"))
for machine in view["machines"]:
    machine["base"] = view["revision"]
    machine["disk_health"]["arrays"] = ["md0"]
    json.dump(machine, open(machine["machine"] + ".json", "w"))
PY
for agent in watcher keeper; do install -o $agent -m 400 lab-01.json lab-02.json /home/$agent/; done
before=$(bare for-each-ref; sha256sum $config)
base=$(field 'd["revision"]' <view)
refused as watcher khnum change plan -token-file token lab-01.json
refused as watcher khnum change propose -token-file token -preview "$base" lab-01.json
refused as keeper khnum change propose -token-file token -preview "$base" lab-02.json
test "$before" = "$(bare for-each-ref; sha256sum $config)"

echo '== another agent opens a pull request through MCP'
cat >/home/keeper/mcp.py <<'PY'
import json, sys, urllib.request
def call(method, params):
    request = urllib.request.Request("http://127.0.0.1:8090/mcp", json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode(),
        {"Authorization": "Bearer " + open("token").read().strip(), "Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
    return json.load(urllib.request.urlopen(request))["result"]
def tool(name, arguments):
    result = call("tools/call", {"name": name, "arguments": arguments})
    assert not result.get("isError"), result
    return json.loads(result["content"][0]["text"])
edit = json.load(open("lab-01.json"))
plan = tool("plan_change", edit)
assert "md0" in plan["diff"] and plan["live"], plan
print(tool("propose_change", dict(edit, preview=plan["revision"]))["revision"])
PY
chmod 644 /home/keeper/mcp.py
revision=$(as keeper python3 mcp.py)
result() { as keeper khnum change result -token-file token "$revision"; }
result | tee /dev/stderr | field '(d["actor"], d["review"], d["in_branch"], d["on_machine"])' | grep -Fx "('agent:keeper', 'pending', False, False)"
test "$(as keeper khnum change propose -token-file token -preview "$base" lab-01.json | field 'd["revision"]')" = "$revision"
grep -q '"arrays":\[\]' $config

echo '== the external review accepts it and the agent follows the result'
noticed() { as watcher khnum change events -token-file token | grep -q "$revision"; }
until_ok noticed
bare notes --ref=khnum-review add -m merged "$revision"
bare update-ref refs/heads/main "$revision" "$base"
applied() { result | field '(d["review"], d["in_branch"], d["on_machine"], [(r["state"], r["health"]) for r in d["followed"]["roles"]])' | grep -Fx "('merged', True, True, [('in_place', 'ok')])"; }
until_ok applied
result
grep -q '"arrays":\["md0"\]' $config

echo '== the caretaker gets each event once it is back'
until_ok test -s /home/panel/refused
systemctl stop panel
touch /home/panel/receiver-up
start_panel
finished() { python3 - "$revision" <<'PY'
import json, sys
read = lambda name: [json.loads(line) for line in open("/home/panel/" + name)]
refused, taken = read("refused"), read("taken")
ids = [e["id"] for e in taken]
assert len(set(ids)) == len(ids) and refused[0]["id"] == ids[0], ids
states = [(e["proposal"]["review"], e["proposal"]["in_branch"]) for e in taken if e["type"] == "proposal" and e["proposal"]["revision"] == sys.argv[1]]
assert states[0] == ("pending", False) and states[-1] == ("merged", True), states
last = [e for e in taken if e["type"] == "machine"][-1]["machine"]
assert last["revision"] == sys.argv[1] and last["roles"][0]["health"] == "ok", last
PY
}
until_ok finished
count=$(wc -l </home/panel/taken)
systemctl start khnum-follow.service
sleep 6
test "$(wc -l </home/panel/taken)" = "$count"
cat /home/panel/taken

echo '== access ends with the token file'
rm /home/panel/keeper-token
refused as keeper khnum change show -token-file token
refused as keeper khnum change propose -token-file token -preview "$base" lab-01.json
as watcher khnum change events -token-file token | field 'len(d["events"])'

echo '== the machine follows the branch without agents'
python3 - <<'PY'
import json
path = "/home/panel/panel.json"
config = json.load(open(path))
del config["agents"], config["events"]
json.dump(config, open(path, "w"))
PY
systemctl stop panel
start_panel
as panel git -C /home/panel/work pull -q --ff-only origin main
as panel sed -i 's/arrays: .*none yet/arrays: [] # none again/' /home/panel/work/machines.yaml
as panel git -C /home/panel/work commit -q -a -m 'Edit by hand'
as panel git -C /home/panel/work push -q origin HEAD:main
until_ok grep -q '"arrays":\[\]' $config
owner() { curl -fsS -H "Authorization: Bearer $(cat /home/panel/owner-token)" http://127.0.0.1:8090/api/declaration; }
until_ok owner
owner | field 'd["can_commit"]' | grep -qx True
echo LAB-PASSED
GUEST
chmod 755 data
chmod 644 data/check
genisoimage -quiet -rock -joliet -volid cidata -output seed.img seed
genisoimage -quiet -rock -joliet -volid LAB -output data.img data
timeout 120 qemu-system-x86_64 -accel kvm -m 1536 -smp 2 -nic user,restrict=on -nographic -no-reboot \
    -drive "file=$image,format=qcow2,if=virtio,snapshot=on" \
    -drive file=seed.img,format=raw,if=virtio,readonly=on \
    -drive file=data.img,format=raw,if=virtio,readonly=on \
    -drive file=drive,format=raw,if=none,id=nvme -device nvme,drive=nvme,serial=lab >console 2>&1 || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
grep -E 'LAB-|^\{|^==|^not applied' console || true
grep -q '^LAB-PASSED' console || { grep -B 30 LAB-FAILED console || tail -30 console; exit 1; }
