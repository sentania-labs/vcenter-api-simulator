#!/usr/bin/env bash
# Phase 2 acceptance smoke: a plain vSphere client (govc) against the
# running simulator, the way an operator would check a vCenter.
#
#   tools/smoke/smoke.sh [--scenario examples/scenarios/ten-clusters.yaml] [--port 18443] [--keep] [--versions] [--powercli]
#
# Builds the simulator, starts it with the scenario in a fresh data
# directory, then with govc: logs in with the scenario's credentials
# (and checks that a wrong password is refused), lists datacenters,
# clusters, hosts and VMs and compares the counts with what the simulator
# says it built, and dumps every identity a client keys on (MoRefs, vSAN
# cluster uuids, host hardware and node uuids, VM uuids and instanceUuids,
# disk uuids). Then it stops the simulator, starts it again on the same
# data directory and checks that the dump is byte-identical: identities
# survive a restart. Exit status is non-zero on any mismatch.
#
# --versions adds govc and REST checks of the 8.0 U3, 9.0, 9.1.1 and 9.1.2 presets and
# of a mixed-ESX cluster; --powercli also runs tools/smoke/smoke.ps1 on the
# mixed-version scenario (needs pwsh; installs PowerCLI).
#
# Needs: go, govc (release binary: https://github.com/vmware/govmomi/releases/tag/v0.56.2),
# python3. No management pack, no Docker.
set -euo pipefail

here=$(cd "$(dirname "$0")/../.." && pwd)
scenario=$here/examples/scenarios/ten-clusters.yaml
port=18443
keep=no
storage=no
versions=no
powercli=no
while [ $# -gt 0 ]; do
  case $1 in
    --scenario) scenario=$2; shift 2 ;;
    --port) port=$2; shift 2 ;;
    --keep) keep=yes; shift ;;
    --storage) storage=yes; shift ;;
    --versions) versions=yes; shift ;;
    --powercli) versions=yes; powercli=yes; shift ;;
    *) echo "unknown argument $1" >&2; exit 2 ;;
  esac
done

work=$(mktemp -d)
cleanup() {
  stop_sim
  if [ $keep = no ]; then rm -rf "$work"; else echo "work dir kept: $work"; fi
}
trap cleanup EXIT

fail() { echo "FAIL $*" >&2; exit 1; }
pass() { echo "PASS $*"; }

sim_pid=
start_sim() {
  "$work/vcsimulator" -scenario "$scenario" -data "$work/data" -listen "127.0.0.1:$port" > "$work/sim-$1.log" 2>&1 &
  sim_pid=$!
  # ready when this process says it listens (not when something else holds the port)
  for _ in $(seq 1 100); do
    if grep -q "vcsimulator: listening on" "$work/sim-$1.log" 2>/dev/null; then
      return 0
    fi
    if ! kill -0 "$sim_pid" 2>/dev/null; then
      break
    fi
    sleep 0.1
  done
  cat "$work/sim-$1.log" >&2
  fail "simulator did not start"
}
stop_sim() {
  if [ -n "$sim_pid" ]; then
    kill "$sim_pid" 2>/dev/null || true
    wait "$sim_pid" 2>/dev/null || true
    sim_pid=
  fi
}

( cd "$here" && go build -o "$work/vcsimulator" ./cmd/vcsimulator )

# credentials: the first user of the scenario (password from the file or,
# with passwordEnv, from the environment). The simulator has no default
# password, so for a scenario without users the smoke supplies its own
# placeholder account the way a deployment does (VCSIM_USERNAME/PASSWORD).
creds=$(python3 - "$scenario" <<'PY'
import os, re, sys
text = open(sys.argv[1]).read()
m = re.search(r"^auth:\s*\n\s+users:\s*\n\s+- name:\s*['\"]?([^'\"\n]+?)['\"]?\s*\n\s+(password|passwordEnv):\s*['\"]?([^'\"\n]+?)['\"]?\s*$", text, re.M)
if not m:
    if re.search(r"(?m)^\s*anyLogin:\s*true\s*$", text):
        print("smoke\tsmoke")
    else:
        print("smoke-operator\tsmoke-placeholder-only\tsupply")
elif m.group(2) == "password":
    print(f"{m.group(1)}\t{m.group(3)}")
else:
    pw = os.environ.get(m.group(3))
    if pw is None:
        sys.exit(f"scenario user {m.group(1)} takes its password from ${m.group(3)}, which is not set")
    print(f"{m.group(1)}\t{pw}")
PY
) || exit 2
IFS=$'\t' read -r username password supply <<< "$creds"
if [ "${supply:-}" = supply ]; then
  export VCSIM_USERNAME=$username VCSIM_PASSWORD=$password
fi

export GOVC_URL="https://127.0.0.1:$port/sdk"
export GOVC_INSECURE=1
export GOVC_PERSIST_SESSION=false   # a cached session would hide a refused login
export GOVC_USERNAME=$username
export GOVC_PASSWORD=$password

expected() { # counts from the simulator's own banner
  python3 - "$work/sim-$1.log" <<'PY'
import re, sys
log = open(sys.argv[1]).read()
m = re.search(r"vcsimulator: (\d+) clusters, (\d+) hosts, (\d+) vms, (\d+) devices", log)
print(" ".join(m.groups()) if m else "0 0 0 0")
PY
}

collect() { # govc object.collect over a container view, as "<kind> <moref> <v1> <v2> ..." lines
  local kind=$1 type=$2; shift 2
  govc object.collect -type "$type" -json / "$@" | python3 -c '
import json, sys
kind = sys.argv[1]
def flat(v):
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, dict):
        if "value" in v and "type" in v:
            return v["value"]
        if "_value" in v:
            return flat(v["_value"])
        return json.dumps(v, sort_keys=True)
    if isinstance(v, list):
        return ",".join(flat(x) for x in v)
    return "-" if v is None or v == "" else str(v)
# govc writes one JSON document per object, back to back
text = sys.stdin.read()
dec = json.JSONDecoder()
objs, pos = [], 0
while True:
    while pos < len(text) and text[pos].isspace():
        pos += 1
    if pos >= len(text):
        break
    doc, pos = dec.raw_decode(text, pos)
    objs.extend(doc if isinstance(doc, list) else [doc])
for obj in objs:
    if not isinstance(obj, dict) or "obj" not in obj:
        continue
    vals = {c["name"]: c.get("val") for c in obj.get("changeSet", []) if isinstance(c, dict)}
    print(kind, obj["obj"]["value"], " ".join(flat(vals.get(p)) for p in sys.argv[2:]))' "$kind" "$@"
}

dump() { # every identity a client keys on, sorted, to $1
  {
    govc about -json | python3 -c 'import json,sys; a=json.load(sys.stdin)["about"]; print("about", a["instanceUuid"], a["apiVersion"], a["build"])'
    collect datacenter Datacenter name parent
    collect cluster ClusterComputeResource name configurationEx.vsanConfigInfo.defaultConfig.uuid configurationEx.vsanConfigInfo.enabled host datastore
    collect host HostSystem name parent summary.hardware.uuid config.vsanHostConfig.clusterInfo.nodeUuid config.vsanHostConfig.clusterInfo.uuid config.storageDevice.scsiLun datastore
    collect vm VirtualMachine name config.uuid config.instanceUuid runtime.host runtime.powerState config.files.vmPathName
    collect datastore Datastore name summary.type summary.url summary.capacity info.membershipUuid info.vmfs.uuid
    # vcsim serves the vDS under the base type (a known gap; a container
    # view of VmwareDistributedVirtualSwitch is empty and govc would wait on it)
    collect vds DistributedVirtualSwitch name uuid summary.hostMember
    collect portgroup DistributedVirtualPortgroup name key host
  } | sort > "$1"
}

echo "== first start"
start_sim first
set -- $(expected first)
want_clusters=$1 want_hosts=$2 want_vms=$3

# a wrong password must be refused, the configured one accepted
if GOVC_PASSWORD="not-the-password" govc about >/dev/null 2>&1; then
  if [ "$username" != smoke ]; then fail "login with a wrong password succeeded"; fi
else
  pass "wrong password refused"
fi
govc about >/dev/null || fail "login with the configured credentials"
pass "Connect: govc about as $username"

n=$(govc find -type c | wc -l); [ "$n" -eq "$want_clusters" ] || fail "clusters: govc sees $n, simulator built $want_clusters"
pass "clusters: $n"
n=$(govc find -type h | wc -l); [ "$n" -eq "$want_hosts" ] || fail "hosts: govc sees $n, simulator built $want_hosts"
pass "Get-VMHost: $n hosts"
n=$(govc find -type m | wc -l); [ "$n" -eq "$want_vms" ] || fail "VMs: govc sees $n, simulator built $want_vms"
pass "Get-VM: $n VMs"
govc ls /*/host/* >/dev/null || fail "govc ls host folder"

if [ "$storage" = yes ]; then
  govc datastore.info -json shared-nfs shared-vmfs > "$work/storage-datastores.json"
  govc host.storage.info -json -t hba -host esx02.cluster-01.dc-01.sim.invalid > "$work/storage-hbas.json"
  govc host.storage.info -json -t lun -host esx02.cluster-01.dc-01.sim.invalid > "$work/storage-luns.json"
  govc metric.sample -n 1 -json /dc-01/datastore/shared-vmfs disk.capacity.latest disk.numberReadAveraged.average > "$work/storage-metrics.json"
  python3 - "$work" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
stores = {d['name']: d for d in json.loads((p/'storage-datastores.json').read_text())['datastores']}
assert stores['shared-nfs']['summary']['type'] == 'NFS'
vmfs = stores['shared-vmfs']
assert vmfs['summary']['type'] == 'VMFS' and vmfs['summary']['freeSpace'] == 10737418240
assert vmfs['info']['vmfs']['extent']
for d in stores.values():
    assert len(d['host']) == 4 and any(not m['mountInfo']['accessible'] for m in d['host'])
hbas = json.loads((p/'storage-hbas.json').read_text())['storageDeviceInfo']['hostBusAdapter']
iscsi = [h for h in hbas if 'iScsiName' in h]
assert len(iscsi) == 2 and all(h['configuredSendTarget'] and h['configuredStaticTarget'] for h in iscsi)
info = json.loads((p/'storage-luns.json').read_text())['storageDeviceInfo']
luns = [lun for lun in info['scsiLun'] if lun.get('vendor') == 'SIMULATR']
assert len(luns) == 1 and luns[0]['operationalState'] == ['lostCommunication']
paths = info['multipathInfo']['lun'][0]['path']
assert len(paths) == 2 and all(path['state'] == 'dead' for path in paths)
assert vmfs['info']['vmfs']['extent'][0]['diskName'] == luns[0]['canonicalName']
metrics = {v['name']: v['value'] for v in json.loads((p/'storage-metrics.json').read_text())['sample'][0]['value']}
assert metrics['disk.capacity.latest'] == [1073741824]
assert metrics['disk.numberReadAveraged.average'] == [0]
PY
  pass "govc storage datastores, adapters, LUN and fault states"
fi

# every host's node uuid on /sdk is unique, every cluster has a vSAN uuid
# and is enabled, every VM is powered on on a host of the inventory
dump "$work/dump-1.txt"
nodes=$(grep '^host ' "$work/dump-1.txt" | awk '{print $6}' | sort | uniq -d | wc -l)
[ "$nodes" -eq 0 ] || fail "duplicate vSAN node uuids"
grep '^cluster ' "$work/dump-1.txt" | awk '$4 == "-" || $5 != "true" {bad=1} END {exit bad}' || fail "a cluster lacks a vSAN uuid or is not vSAN-enabled"
grep '^vm ' "$work/dump-1.txt" | awk '$7 != "poweredOn" {bad=1} END {exit bad}' || fail "a VM is not powered on"
[ "$(grep -c '^vds ' "$work/dump-1.txt")" -ge 1 ] || fail "no vDS in the inventory"
grep -q 'key-vim.host.ScsiDisk' "$work/dump-1.txt" || fail "no host disks dumped"
pass "identities dumped: $(wc -l < "$work/dump-1.txt") lines"

echo "== restart on the same data directory"
stop_sim
start_sim second
dump "$work/dump-2.txt"
if ! diff -u "$work/dump-1.txt" "$work/dump-2.txt" > "$work/dump.diff"; then
  head -40 "$work/dump.diff" >&2
  fail "identities changed across the restart"
fi
pass "identities identical across restart ($(wc -l < "$work/dump-2.txt") lines)"
if [ $versions = yes ]; then
  stop_sim
  # these scenarios have no users: supply the placeholder account
  username=smoke-operator password=smoke-placeholder-only
  export VCSIM_USERNAME=$username VCSIM_PASSWORD=$password
  export GOVC_USERNAME=$username GOVC_PASSWORD=$password

  # One vCenter release with hosts that follow it: the vCenter, every host,
  # the REST appliance version and the vSAN service version must agree.
  # check_release <preset> <vc version> <vc build> <api> <esx version> <esx build> <REST version> <vSAN namespace> <vc fullName> <vc patchLevel> <esx fullName> <esx patchLevel>
  check_release() {
    local preset=$1 vcver=$2 vcbuild=$3 api=$4 esxver=$5 esxbuild=$6 rest=$7 vsan=$8 vcfull=$9 vcpatch=${10} esxfull=${11} esxpatch=${12}
    echo "== $preset vCenter with hosts of the same release"
    stop_sim
    rm -rf "$work/data"
    printf 'seed: smoke-%s\ndatacenters:\n  - name: dc-01\n    clusters: 1\nvcenterVersion: {preset: "%s"}\n' "$preset" "$preset" > "$work/release.yaml"
    scenario=$work/release.yaml
    start_sim "release-$preset"
    govc about -json | VER=$vcver BUILD=$vcbuild API=$api python3 -c 'import json,os,sys; a=json.load(sys.stdin)["about"]; sys.exit(0 if (a["version"], a["build"], a["apiVersion"]) == (os.environ["VER"], os.environ["BUILD"], os.environ["API"]) else f"vCenter about: {a}")' || fail "$preset: govc about does not report the preset"
    # the vCenter card in VCF Operations reads version.patchLevel.build
    govc about -json | FULL=$vcfull PATCH=$vcpatch python3 -c 'import json,os,sys; a=json.load(sys.stdin)["about"]; sys.exit(0 if (a["fullName"], a.get("patchLevel", "")) == (os.environ["FULL"], os.environ["PATCH"]) else f"vCenter about: {a}")' || fail "$preset: vCenter fullName or patchLevel is not as the real product serves it"
    local hostforms want
    hostforms=$(collect host h config.product.fullName config.product.patchLevel config.product.name | awk '{ $1=$2=""; print }' | sort -u | sed 's/^ *//')
    want="$esxfull ${esxpatch:--} VMware ESXi"
    [ "$hostforms" = "$want" ] || fail "$preset: host product forms are '$hostforms', not '$want'"
    local hostproducts
    hostproducts=$(govc object.collect -s -type h / config.product.version config.product.build config.product.apiVersion | paste - - - | sort -u)
    [ "$hostproducts" = "$(printf '%s\t%s\t%s' "$esxver" "$esxbuild" "$api")" ] || fail "$preset: host products are '$hostproducts'"
    local token
    token=$(curl -sk -X POST -u "$username:$password" "https://127.0.0.1:$port/api/session" | tr -d '"')
    curl -sk -H "vmware-api-session-id: $token" "https://127.0.0.1:$port/api/appliance/system/version" | VER=$rest BUILD=$vcbuild python3 -c 'import json,os,sys; v=json.load(sys.stdin); sys.exit(0 if v["version"] == os.environ["VER"] and v["build"] == os.environ["BUILD"] else f"REST version: {v}")' || fail "$preset: REST appliance version does not follow the preset"
    curl -sk "https://127.0.0.1:$port/sdk/vsanServiceVersions.xml" | grep -q "<namespace><name>urn:vsan</name><version>$vsan</version>" || fail "$preset: vSAN service version is not $vsan"
    pass "$preset: govc about, host products, REST and vSAN service versions"
  }
  check_release 8.0u3 8.0.3 24022515 8.0.3.0 8.0.3 24022510 8.0.3.00000 8.0.0.4 "VMware vCenter Server 8.0.3.00000.24022515" "" "VMware ESXi 8.0.3 build-24022510" ""
  check_release 9.0 9.0.0 24755230 9.0.0.0 9.0.0 24755229 9.0.0.0 9.0.0.0 "VMware vCenter Server 9.0.0.0.24755230" "" "VMware ESXi 9.0.0.0.24755229" "0.0"
  check_release 9.1.1 9.1.1 25784172 9.1.1.0 9.1.1 25782009 9.1.1.0100 9.1.1.0 "VMware vCenter Server 9.1.1.0100.25784172" 0100 "VMware ESXi 9.1.1.0100.25782009" 1.0100
  check_release 9.1.2 9.1.2 25946533 9.1.2.0 9.1.2 25946735 9.1.2.0 9.1.2.0 "VMware vCenter Server 9.1.2.0.25946533" 0 "VMware ESXi 9.1.2.0.25946735" 2.0

  echo "== mixed versions: 9.0 vCenter, one 8.0 U3 cluster with one 9.0 host"
  stop_sim
  scenario=$here/tools/smoke/versions.yaml
  rm -rf "$work/data"
  start_sim versions
  govc about -json | python3 -c 'import json,sys; a=json.load(sys.stdin)["about"]; sys.exit(0 if (a["version"], a["build"], a["apiVersion"]) == ("9.0.0", "24755230", "9.0.0.0") else f"vCenter about: {a}")' || fail "govc about does not report the 9.0 vCenter"
  pass "govc about: vCenter 9.0.0 build 24755230"
  products=$(govc object.collect -s -type h / name config.product.version config.product.apiVersion | paste - - - | sort)
  want=$(printf '%s\n' \
    "esx01.cluster-01.dc-01.sim.invalid	9.0.0	9.0.0.0" \
    "esx02.cluster-01.dc-01.sim.invalid	8.0.3	8.0.3.0" \
    "esx03.cluster-01.dc-01.sim.invalid	8.0.3	8.0.3.0" \
    "esx04.cluster-01.dc-01.sim.invalid	8.0.3	8.0.3.0" \
    "esx01.cluster-02.dc-01.sim.invalid	9.0.0	9.0.0.0" \
    "esx02.cluster-02.dc-01.sim.invalid	9.0.0	9.0.0.0" \
    "esx03.cluster-02.dc-01.sim.invalid	9.0.0	9.0.0.0" \
    "esx04.cluster-02.dc-01.sim.invalid	9.0.0	9.0.0.0" | sort)
  [ "$products" = "$want" ] || { diff <(echo "$want") <(echo "$products") >&2; fail "host product versions are not mixed as configured"; }
  pass "govc host products: 8.0 U3 cluster with one 9.0 host, 9.0 cluster"
  token=$(curl -sk -X POST -u "$username:$password" "https://127.0.0.1:$port/api/session" | tr -d '"')
  curl -sk -H "vmware-api-session-id: $token" "https://127.0.0.1:$port/api/appliance/system/version" | python3 -c 'import json,sys; v=json.load(sys.stdin); sys.exit(0 if v["version"] == "9.0.0.0" and v["build"] == "24755230" else f"REST version: {v}")' || fail "REST appliance version does not follow the 9.0 vCenter"
  pass "REST /api/appliance/system/version: 9.0.0.0"
  curl -sk "https://127.0.0.1:$port/sdk/vsanServiceVersions.xml" | grep -q '<version>9.0.0.0</version>' || fail "vSAN service versions do not follow the 9.0 vCenter"
  pass "vSAN service versions: 9.0.0.0"
  if [ $powercli = yes ]; then
    pwsh -NoLogo -File "$here/tools/smoke/smoke.ps1" -Server 127.0.0.1 -Port "$port" -Install -Hosts 8 -VMs 16 \
      -User "$username" -Password "$password" \
      -ExpectedVCenterVersion 9.0.0 \
      -ExpectedHostVersions esx01.cluster-01.dc-01.sim.invalid=9.0.0,esx02.cluster-01.dc-01.sim.invalid=8.0.3,esx01.cluster-02.dc-01.sim.invalid=9.0.0 \
      || fail "PowerCLI does not see the mixed versions"
    pass "PowerCLI: vCenter 9.0.0, mixed host versions"
  fi
fi
echo "smoke: all checks passed"
