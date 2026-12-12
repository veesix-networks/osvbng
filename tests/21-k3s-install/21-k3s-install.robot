# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The phase 1 install path (ADR 0050, ADR 0051, research/helm-chart.md,
HLM-1 to HLM-4, HLM-10 to HLM-12, HLM-16 to HLM-24, HLM-26; ADR 0052,
DPP-7 and DPP-9 for the SR-IOV device plugin): a k3s
node in containerlab takes the UP's place on tests/01's links, the
osvbng-cp and osvbng-up charts install from the tree, the configuration
arrives by the chart's seed, and tests/01's shape passes through it:
the pool at the core, blaster's dual-stack subscriber online, all six
flows both ways. Then what the charts promise the operator: an agent
kill keeps VPP and the traffic, the restart-dataplane action restarts
VPP inside the running pod, a helm upgrade leaves the UP pod running
until it is deleted, a replaced UP pod forwards from its mirror with
the CP gone, and a replaced CP pod replays its journal over the
configuration in its Secrets.

The CP's gNMI listener is on the pod's loopback (ADR 0050 point 12);
the suite reads it through a kubectl port-forward inside the k3s node,
which tests/lib/gnmi-get.sh and gnmi-action.sh reach from the node's
network namespace as GNMI_ADDR. The lab images are the coverage builds
of tests/build-images.sh; the charts set no GOCOVERDIR, so this suite
harvests no coverage.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../gnmi.robot
Resource            ../k3s.robot

Suite Setup         Deploy K3s Lab
Suite Teardown      Destroy K3s Lab

*** Variables ***
${lab-name}         osvbng-k3s-install
${lab-file}         ${CURDIR}/21-k3s-install.clab.yml
${k3s}              clab-${lab-name}-k3s
${k3s-addr}         172.31.100.240
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${repo}             ${CURDIR}/../..
${cp-ns}            osvbng-cp
${up-ns}            osvbng-up
${logical-up}       up-lab-1
${gnmi-forward}     127.0.0.1:19339
${session-count}    1
@{images}           osvbng-dev:latest    osvbng-up:local    redis:7-alpine

*** Test Cases ***
The Two Charts Install As Separate Releases
    [Documentation]    HLM-1, HLM-2, HLM-3: osvbng-cp and osvbng-up are two
    ...    releases in two namespaces with their own pods, the UP
    ...    reaching the CP's SCi and CPRi through the CP release's
    ...    Service, the images by pinned tag pulled IfNotPresent from
    ...    the node's store.
    FOR    ${release}    ${ns}    IN    osvbng-cp    ${cp-ns}    osvbng-up    ${up-ns}
        ${status} =    Helm Should Succeed    status    ${release}    -n    ${ns}    -o    json
        ${status} =    Evaluate    json.loads($status)['info']['status']    modules=json
        Should Be Equal    ${status}    deployed
    END
    ${up} =    UP Pod
    ${policy} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].imagePullPolicy}
    Should Be Equal    ${policy}    IfNotPresent
    Pod Log Should Contain    ${up-ns}    ${up}    "msg":"osvbng-up starting"    "cp":"osvbng-cp.osvbng-cp.svc:9500","cpri":"osvbng-cp.osvbng-cp.svc:9501"
    Wait For State Leaf    ${k3s}    /user-planes/user-plane[name=${logical-up}]/state/associated    True

The CP And Its Redis Run Under The Restricted Standard
    [Documentation]    HLM-17, HLM-11: the CP's namespace enforces the
    ...    Restricted Pod Security Standard, so both pods running is the
    ...    admission's verdict; Redis keeps no snapshot, no append-only
    ...    file and no claim.
    ${level} =    Kubectl Should Succeed    get    ns    ${cp-ns}    -o    jsonpath={.metadata.labels.pod-security\\.kubernetes\\.io/enforce}
    Should Be Equal    ${level}    restricted
    Wait Until Keyword Succeeds    60s    2s    Pods Should Be Ready    ${cp-ns}    2
    ${args} =    Kubectl Should Succeed    get    deploy    -n    ${cp-ns}    osvbng-cp-redis    -o    jsonpath={.spec.template.spec.containers[0].args}
    Should Contain    ${args}    "--save",""
    Should Contain    ${args}    "--appendonly","no"
    ${claims} =    Kubectl Should Succeed    get    pvc    -n    ${cp-ns}    -o    name
    Should Be Equal    ${claims.strip()}    persistentvolumeclaim/journal-osvbng-cp-0

The UP Pod Holds Four Capabilities And Its Devices Without Privilege
    [Documentation]    HLM-17, ADR 0051: no privileged flag, the four
    ...    capabilities, AppArmor unconfined, tun and vhost-net from the
    ...    device plugin, in a namespace labelled Privileged; and that is
    ...    enough: linux-cp's taps exist and the kernel mirror carries
    ...    the core interface FRR routes over.
    ${up} =    UP Pod
    ${ctx} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].securityContext}
    Should Not Contain    ${ctx}    privileged
    Should Contain    ${ctx}    "add":["NET_ADMIN","SYS_ADMIN","IPC_LOCK","SYS_NICE"]
    ${limits} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].resources.limits}
    Should Contain    ${limits}    "devic.es/tun":"1"
    Should Contain    ${limits}    "devic.es/vhost-net":"1"
    ${level} =    Kubectl Should Succeed    get    ns    ${up-ns}    -o    jsonpath={.metadata.labels.pod-security\\.kubernetes\\.io/enforce}
    Should Be Equal    ${level}    privileged
    Wait Until Keyword Succeeds    60s    2s    UP Pod Exec Should Succeed    ip -n dataplane link show ci-core0
    ${taps} =    VPP In Pod    show interface
    Should Contain    ${taps}    tap4096

The SR-IOV Device Plugin Advertises Only What Its Selectors Name
    [Documentation]    DPP-7, DPP-9, ADR 0052 points 2 and 3: the SR-IOV
    ...    network device plugin of deploy/helm/prerequisites, as shipped,
    ...    runs on the node with its per-role resources, and since its
    ...    selectors name functions by PF and address on vfio-pci and the
    ...    node bound none, it advertises nothing: no device of the host,
    ...    the management NIC included, becomes a veesix.net resource. An
    ...    UP of af_packet ports requests none.
    Wait Until Keyword Succeeds    120s    2s    Kubectl Should Succeed    rollout    status    -n    kube-system
    ...    daemonset/kube-sriov-device-plugin    --timeout\=1s
    ${log} =    Kubectl Should Succeed    logs    -n    kube-system    daemonset/kube-sriov-device-plugin
    Should Contain    ${log}    veesix.net
    Should Contain    ${log}    access0
    ${alloc} =    Kubectl Should Succeed    get    node    k3s    -o    jsonpath={.status.allocatable}
    Should Not Contain    ${alloc}    veesix.net/
    ${up} =    UP Pod
    ${limits} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].resources.limits}
    Should Not Contain    ${limits}    veesix.net/
    ${env} =    UP Pod Exec Should Succeed    printenv OSVBNG_DPDK_PORTS || true
    Should Be Empty    ${env}

The Seed Commits Generation 1 As A Secret
    [Documentation]    HLM-5, HLM-7, HLM-8, HLM-9, CPT-23: the chart's
    ...    seed is committed once on the empty store as generation 1 by
    ...    the bootstrap principal, and the generation is a Secret of
    ...    type veesix.net/config-generation, written through the Role
    ...    on Secrets in the CP's namespace alone; the same Role grants
    ...    get, create and update on Leases for the shard's leader
    ...    election (ADR 0055 point 1) and nothing cluster-wide.
    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    "msg":"configuration committed","generation":1,"principal":"bootstrap"
    ${type} =    Kubectl Should Succeed    get    secret    -n    ${cp-ns}    osvbng-cp-gen-1    -o    jsonpath={.type}
    Should Be Equal    ${type}    veesix.net/config-generation
    ${verbs} =    Kubectl Should Succeed    get    role    -n    ${cp-ns}    osvbng-cp-config-store    -o    jsonpath={.rules}
    Should Be Equal    ${verbs}    [{"apiGroups":[""],"resources":["secrets"],"verbs":["create","get","list","patch","delete"]},{"apiGroups":["coordination.k8s.io"],"resources":["leases"],"verbs":["get","create","update"]}]
    ${cluster} =    Kubectl Should Succeed    get    clusterrolebinding    -o    jsonpath={.items[*].subjects[?(@.namespace=="${cp-ns}")].name}
    Should Be Empty    ${cluster}

The One Replica Leads By The Lease
    [Documentation]    CPT-2, CPT-21, CPT-24: the chart's CP is a Lease
    ...    candidate named by its pod and the one replica holds the
    ...    Lease <release>-<shard>, acquired through the Role; the
    ...    readiness probe on the SCi port is what names the leader to
    ...    the Services, and the replica state and show say LEADER.
    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    "msg":"lease acquired","lease":"osvbng-cp-shard-0"
    ${holder} =    Kubectl Should Succeed    get    lease    -n    ${cp-ns}    osvbng-cp-shard-0    -o    jsonpath={.spec.holderIdentity}
    Should Be Equal    ${holder}    osvbng-cp-0.osvbng-cp-replicas
    ${governing} =    Kubectl Should Succeed    get    statefulset    -n    ${cp-ns}    osvbng-cp    -o    jsonpath={.spec.serviceName}
    Should Be Equal    ${governing}    osvbng-cp-replicas
    ${headless} =    Kubectl Should Succeed    get    service    -n    ${cp-ns}    osvbng-cp-replicas    -o    jsonpath={.spec.clusterIP}
    Should Be Equal    ${headless}    None
    ${ports} =    Kubectl Should Succeed    get    service    -n    ${cp-ns}    osvbng-cp-replicas    -o    jsonpath={.spec.ports[*].name}
    Should Be Equal    ${ports}    sci ship
    ${ports} =    Kubectl Should Succeed    get    service    -n    ${cp-ns}    osvbng-cp    -o    jsonpath={.spec.ports[*].name}
    Should Be Equal    ${ports}    sci cpri
    ${out} =    Kubectl Should Succeed    exec    -n    ${cp-ns}    osvbng-cp-0    --    osvbng    show    replica
    Should Contain    ${out}    role: LEADER
    Should Contain    ${out}    holder: osvbng-cp-0.osvbng-cp-replicas
    Should Not Contain    ${out}    followers

A Second Replica Follows And Is Not An Endpoint
    [Documentation]    CPT-2, CPT-8, CPT-17: scaled to two, the new
    ...    replica finds the Lease held, follows with no SCi listener,
    ...    so it never becomes ready and the SCi Service routes to the
    ...    leader alone; it dials the holder by its name under the
    ...    headless Service, is fed the leader's journal by snapshot
    ...    and shows on the leader with zero lag; scaled back, its
    ...    graceful stop leaves the Lease with the leader and the UP's
    ...    association never moved.
    [Teardown]    Restore The CP
    Kubectl Should Succeed    scale    statefulset    -n    ${cp-ns}    osvbng-cp    --replicas\=2
    # The new pod's claim is provisioned first; what held it up is in
    # its description when it never ran.
    Wait Until Keyword Succeeds    180s    5s    Pod Should Be Running    ${cp-ns}    osvbng-cp-1
    Wait Until Keyword Succeeds    60s    2s    Pod Log Should Contain    ${cp-ns}    osvbng-cp-1    "msg":"osvbng-cp following","version":"dev","lease":"osvbng-cp-shard-0","replica":"osvbng-cp-1.osvbng-cp-replicas"
    Wait Until Keyword Succeeds    30s    2s    Pod Log Should Contain    ${cp-ns}    osvbng-cp-1    "msg":"lease held","lease":"osvbng-cp-shard-0","holder":"osvbng-cp-0.osvbng-cp-replicas"
    Wait Until Keyword Succeeds    30s    2s    Pod Log Should Contain    ${cp-ns}    osvbng-cp-1    "msg":"shipping from","holder":"osvbng-cp-0.osvbng-cp-replicas"
    Wait Until Keyword Succeeds    30s    2s    Pod Log Should Contain    ${cp-ns}    osvbng-cp-1    "msg":"snapshot applied"
    Wait Until Keyword Succeeds    30s    2s    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    "msg":"follower caught up","follower":"osvbng-cp-1.osvbng-cp-replicas"
    Sleep    10s
    ${out} =    Kubectl Should Succeed    exec    -n    ${cp-ns}    osvbng-cp-0    --    osvbng    show    replica
    Should Contain    ${out}    follower[name=osvbng-cp-1.osvbng-cp-replicas]
    Should Contain    ${out}    lag: 0
    ${lag} =    State Leaf    ${k3s}    /system/state/replica/followers/follower[name=osvbng-cp-1.osvbng-cp-replicas]/state/lag
    Should Be Equal As Strings    ${lag}    0
    ${ready} =    Kubectl Should Succeed    get    pod    -n    ${cp-ns}    osvbng-cp-1    -o    jsonpath={.status.conditions[?(@.type=="Ready")].status}
    Should Be Equal    ${ready}    False
    ${endpoints} =    Kubectl Should Succeed    get    endpoints    -n    ${cp-ns}    osvbng-cp    -o    jsonpath={.subsets[*].addresses[*].targetRef.name}
    Should Be Equal    ${endpoints}    osvbng-cp-0
    Pod Log Should Not Contain    ${cp-ns}    osvbng-cp-1    "msg":"osvbng-cp serving"
    ${holder} =    Kubectl Should Succeed    get    lease    -n    ${cp-ns}    osvbng-cp-shard-0    -o    jsonpath={.spec.holderIdentity}
    Should Be Equal    ${holder}    osvbng-cp-0.osvbng-cp-replicas
    ${epoch} =    State Leaf    ${k3s}    /user-planes/user-plane[name=${logical-up}]/state/association-epoch
    Kubectl Should Succeed    scale    statefulset    -n    ${cp-ns}    osvbng-cp    --replicas\=1
    Wait Until Keyword Succeeds    120s    2s    Pods Should Be Ready    ${cp-ns}    2
    ${holder} =    Kubectl Should Succeed    get    lease    -n    ${cp-ns}    osvbng-cp-shard-0    -o    jsonpath={.spec.holderIdentity}
    Should Be Equal    ${holder}    osvbng-cp-0.osvbng-cp-replicas
    ${out} =    Kubectl Should Succeed    exec    -n    ${cp-ns}    osvbng-cp-0    --    osvbng    show    replica
    Should Not Contain    ${out}    followers
    ${same} =    State Leaf    ${k3s}    /user-planes/user-plane[name=${logical-up}]/state/association-epoch
    Should Be Equal    ${same}    ${epoch}    the follower's life moved the UP's association

The UP Pod Is Guaranteed On An Exclusive Cpuset
    [Documentation]    HLM-12, HLM-13, HLM-25: three whole CPUs make the
    ...    pod Guaranteed, the static CPU manager gives it a set without
    ...    the reserved 0 and 1, VPP's main thread takes the set's first
    ...    CPU through the rendered relative main-core, FRR runs on that
    ...    CPU alone, and the agent on the two this VPP, which has no
    ...    workers, leaves spare (ADR 0102).
    ${up} =    UP Pod
    ${qos} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.status.qosClass}
    Should Be Equal    ${qos}    Guaranteed
    ${set} =    UP Pod Exec Should Succeed    awk '/^Cpus_allowed_list:/ {print $2}' /proc/1/status
    ${cpus} =    Expand CPU List    ${set}
    Length Should Be    ${cpus}    3
    List Should Not Contain Value    ${cpus}    0
    List Should Not Contain Value    ${cpus}    1
    ${conf} =    UP Pod Exec Should Succeed    cat /run/vpp/startup.conf
    Should Contain    ${conf}    cpu { relative main-core 0 }
    ${out} =    VPP In Pod    show threads
    ${main} =    Get Regexp Matches    ${out}    (?m)^\\d+\\s+vpp_main\\s.*?\\(\\d+\\)\\s+(\\d+)    1
    Should Be Equal    ${main}[0]    ${cpus}[0]
    FOR    ${process}    IN    zebra    bgpd    watchfrr
        ${allowed} =    UP Pod Exec Should Succeed    grep Cpus_allowed_list /proc/$(pgrep -o -x ${process})/status | cut -f2
        Should Be Equal    ${allowed}    ${cpus}[0]    ${process} may run on ${allowed}
    END
    Wait Until Keyword Succeeds    30s    2s    Agent Runs On The Spare CPUs    ${cpus}[1:]

The Buffer Pool Is On The Pod's Hugepages
    [Documentation]    HLM-14: the chart requests 256 MiB of 2 MiB pages
    ...    equal to the limit with a HugePages emptyDir, and passes the
    ...    size and the limit from the downward API; the buffer pool is
    ...    on 2 MiB pages, never VPP's silent fallback.
    ${budget} =    UP Pod Exec Should Succeed    printenv OSVBNG_HUGEPAGES
    Should Be Equal    ${budget}    268435456
    ${physmem} =    VPP In Pod    show physmem
    Should Contain    ${physmem}    arena 'buffers-numa-0' pages 19 subpage-size 2M
    ${up} =    UP Pod
    Pod Log Should Not Contain    ${up-ns}    ${up}    falling back to non-hugepage

The Ports Arrive By Role And The Node Id Is The Node's
    [Documentation]    HLM-16, HLM-23, HLM-4: Multus host-device moved
    ...    the node's eth1 and eth2 into the pod named by their roles, so
    ...    VPP's ports are host-access0 and host-core0 with no device
    ...    name in the agent's settings; the node id is the node's name
    ...    from the downward API, the logical UP the release's; the
    ...    driver rendered startup.conf from settings, none mounted.
    ${up} =    UP Pod
    ${ifs} =    VPP In Pod    show interface
    Should Contain    ${ifs}    host-access0
    Should Contain    ${ifs}    host-core0
    ${ports} =    UP Pod Exec Should Succeed    printenv OSVBNG_HOST_PORTS
    Should Be Equal    ${ports}    access0:access0;core0:core0
    Pod Log Should Contain    ${up-ns}    ${up}    "msg":"osvbng-up starting"    "node":"k3s","logical_up":"${logical-up}"
    ${mounts} =    UP Pod Exec Should Succeed    cat /proc/1/mountinfo
    Should Not Contain    ${mounts}    startup.conf

The First VPP Started After The First Sync
    [Documentation]    HLM-21 (ADR 0048 point 9): the first pod's agent
    ...    started with nothing applied and launched VPP only once the
    ...    CP's welcome had begun the first full sync.
    ${up} =    UP Pod
    ${log} =    Kubectl Should Succeed    logs    -n    ${up-ns}    ${up}
    ${start} =    Get Lines Containing String    ${log}    "msg":"osvbng-up starting"
    Should Contain    ${start}    "applied_generation":0
    ${order} =    Evaluate    [l for l in $log.splitlines() if '"msg":"vpp launched"' in l or ('"msg":"welcome"' in l and '"full_sync":true' in l)]
    Should Not Be Empty    ${order}    neither a sync nor a launch logged
    Should Contain    ${order}[0]    "msg":"welcome"    VPP launched before the first sync: ${order}

The UP Pod Advertises MPLS And Takes The Enabled Core Interface Without Privilege
    [Documentation]    HLM-27, HLM-28, HLM-29 (ADR 0057 points 4 and 7
    ...    and the amendment of 2026-11-15): the seed's core interface is
    ...    mpls-enabled and the pod took it with no privileged flag. The
    ...    driver sized the label table of its dataplane namespace
    ...    through the procfs it mounted itself while the container's
    ...    own /proc/sys stayed the runtime's read-only bind; the UP
    ...    advertises mpls; VPP carries MPLS on the uplink; the audit is
    ...    clean; the devices still arrive from the device plugin.
    ${up} =    UP Pod
    ${ctx} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].securityContext}
    Should Not Contain    ${ctx}    privileged
    Wait For State Leaf    ${k3s}    /user-planes/user-plane[name=${logical-up}]/state/capabilities/mpls    True
    Wait For Audit Clean In Pod
    ${labels} =    UP Pod Exec Should Succeed    ip netns exec dataplane sysctl -n net.mpls.platform_labels
    Should Be Equal As Integers    ${labels}    1048575    the dataplane namespace's label table is ${labels}
    ${mounts} =    UP Pod Exec Should Succeed    grep -E ' /proc/sys | /run/osvbng/proc ' /proc/self/mountinfo
    ${sys} =    Get Lines Containing String    ${mounts}    ${SPACE}/proc/sys${SPACE}
    Should Match Regexp    ${sys}    /proc/sys ro,    the container's /proc/sys is no longer the runtime's read-only bind
    ${own} =    Get Lines Containing String    ${mounts}    ${SPACE}/run/osvbng/proc${SPACE}
    Should Match Regexp    ${own}    /run/osvbng/proc rw,    the driver's own procfs is not mounted
    ${mpls} =    VPP In Pod    show mpls interface
    Should Contain    ${mpls}    host-core0    VPP has no MPLS on the uplink
    ${limits} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].resources.limits}
    Should Contain    ${limits}    "devic.es/vhost-net":"1"

The One-Member Group Advertises The Pool
    [Documentation]    HLM-26, as tests/01: OSPF and iBGP from the UP
    ...    pod's FRR to the core, the pool at the core with the active
    ...    policy, the blaster's network in VPP's table.
    Wait For OSPF Full Neighbors On Core    ${core}    1
    Wait For Core BGP Peer Established    ${core}    10.254.0.1
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Route Should Be Via    ${core}    10.1.1.0/24    10.100.1.1
    Core Path From Should Have Local Preference    ${core}    10.1.1.0/24    10.254.0.1    200
    Wait Until Keyword Succeeds    30s    1s    Pod FIB Should Contain    10.100.0.0/24

Subscriber Comes Online End To End
    [Documentation]    HLM-26, as tests/01: blaster's dual-stack session
    ...    is established and programmed in bng_ipoe in the pod.
    Wait For Audit Clean In Pod
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait Until Keyword Succeeds    45s    1s    Sessions In Pod Should Be    ${session-count}
    Wait For Subscribers Over gNMI    ${k3s}    ${session-count}

Session Traffic Forwards Both Ways
    [Documentation]    HLM-26, as tests/01: all six flows verified by
    ...    blaster's receive side, access to core and back.
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=6

The CLI In The CP Pod Lists The Session
    [Documentation]    HLM-24: with no TLS secrets the listener is on
    ...    the CP pod's loopback in plaintext and no gNMI Service exists;
    ...    the operator reaches it with kubectl exec and the CLI in the
    ...    image.
    ${services} =    Kubectl Should Succeed    get    svc    -n    ${cp-ns}    -o    name
    Should Not Contain    ${services}    gnmi
    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    "msg":"gnmi serving","listen":"127.0.0.1:9339","tls":false
    ${out} =    Kubectl Should Succeed    exec    -n    ${cp-ns}    osvbng-cp-0    --    osvbng    show    subscribers
    ${rows} =    Evaluate    [l for l in $out.splitlines()[1:] if l.strip()]
    Length Should Be    ${rows}    ${session-count}
    Should Contain    ${rows}[0]    ESTABLISHED

An Agent Kill Keeps VPP And The Traffic
    [Documentation]    HLM-18: the agent killed inside the pod is
    ...    respawned by the entrypoint; the container never restarts,
    ...    VPP keeps its PID and is adopted, and no flow pauses.
    ${pid} =    VPP PID In Pod
    ${restarts} =    UP Container Restarts
    ${up} =    UP Pod
    ${adoptions} =    Pod Log Count    ${up-ns}    ${up}    "msg":"dataplane adopted"
    UP Pod Exec Should Succeed    pkill -x osvbng-up
    Wait Until Keyword Succeeds    30s    1s    Pod Log Count Exceeds    ${up-ns}    ${up}    "msg":"dataplane adopted"    ${adoptions}
    ${new} =    VPP PID In Pod
    Should Be Equal    ${new}    ${pid}    VPP restarted across the agent kill
    ${after} =    UP Container Restarts
    Should Be Equal    ${after}    ${restarts}    the container restarted
    Sleep    5s
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=6
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=6

The Restart-Dataplane Action Restarts VPP Inside The Pod
    [Documentation]    HLM-20 (ADR 0049): the action, acknowledged,
    ...    starts a new VPP under the same container, the UP reports the
    ...    new epoch, and the session is programmed again and forwards.
    ${pid} =    VPP PID In Pod
    ${restarts} =    UP Container Restarts
    ${out} =    Invoke Action    ${k3s}    /user-planes/user-plane[name=${logical-up}]/restart-dataplane    {"acknowledge-disruption": true, "message": "k3s suite"}
    Should Be True    int(${out}[dataplane-epoch]) >= 2
    ${new} =    VPP PID In Pod
    Should Not Be Equal    ${new}    ${pid}    the action did not start a new VPP
    ${after} =    UP Container Restarts
    Should Be Equal    ${after}    ${restarts}    the container restarted
    Wait Until Keyword Succeeds    60s    1s    Sessions In Pod Should Be    ${session-count}
    Wait Until Keyword Succeeds    60s    2s    Downstream Keeps Arriving

A Helm Upgrade Leaves The UP Pod Running Until It Is Deleted
    [Documentation]    HLM-19: an upgrade that changes the UP's template
    ...    (the log level) changes the DaemonSet and nothing running: the
    ...    same pod, the same VPP, none of the pods updated; deleting the
    ...    pod is the operator's restart and brings the new template.
    ${up} =    UP Pod
    ${pid} =    VPP PID In Pod
    Helm Should Succeed    upgrade    osvbng-up    ${repo}/deploy/helm/osvbng-up    -n    ${up-ns}
    ...    -f    ${CURDIR}/config/up-values.yaml    --set    logLevel=info
    ${generation} =    Kubectl Should Succeed    get    ds    -n    ${up-ns}    osvbng-up    -o    jsonpath={.metadata.generation}
    Should Be Equal    ${generation}    2
    Sleep    10s
    ${same} =    UP Pod
    Should Be Equal    ${same}    ${up}    the upgrade replaced the UP pod
    ${still} =    VPP PID In Pod
    Should Be Equal    ${still}    ${pid}    the upgrade restarted VPP
    ${updated} =    Kubectl Should Succeed    get    ds    -n    ${up-ns}    osvbng-up    -o    jsonpath={.status.updatedNumberScheduled}
    Should Be True    '${updated}' in ('', '0')    ${updated} pod(s) took the new template
    Downstream Keeps Arriving

A Replaced UP Pod Forwards From Its Mirror Without The CP
    [Documentation]    HLM-22, HLM-19: with the CP scaled away, the UP
    ...    pod is deleted; the new pod, on the upgraded template, finds
    ...    the mirror on the node's hostPath, launches VPP from it with no
    ...    CP and forwards the session again, routing included. The CP
    ...    comes back and the UP associates.
    [Teardown]    Restore The CP
    ${up} =    UP Pod
    Kubectl Should Succeed    scale    statefulset    -n    ${cp-ns}    osvbng-cp    --replicas\=0
    Wait Until Keyword Succeeds    60s    2s    Pods Should Be Ready    ${cp-ns}    1
    Kubectl Should Succeed    delete    pod    -n    ${up-ns}    ${up}    --wait\=true
    Wait Until Keyword Succeeds    90s    2s    UP Pod Should Be Running
    ${new} =    UP Pod
    Should Not Be Equal    ${new}    ${up}
    ${level} =    UP Pod Exec Should Succeed    printenv OSVBNG_LOG_LEVEL
    Should Be Equal    ${level}    info
    Wait Until Keyword Succeeds    60s    1s    Pod Log Should Contain    ${up-ns}    ${new}    reprogrammed from mirror
    Wait Until Keyword Succeeds    60s    1s    Sessions In Pod Should Be    ${session-count}
    Wait Until Keyword Succeeds    90s    1s
    ...    Core Route Should Be Via    ${core}    10.1.1.0/24    10.100.1.1
    Wait Until Keyword Succeeds    60s    2s    Downstream Keeps Arriving
    Wait Until Keyword Succeeds    60s    2s    Upstream Keeps Arriving
    Pod Log Should Not Contain    ${up-ns}    ${new}    "msg":"welcome"

A Replaced CP Pod Replays Its Journal Over The Stored Configuration
    [Documentation]    HLM-10, HLM-7: the CP pod deleted comes back on
    ...    its claim, ignores the seed because the store holds
    ...    generations, replays the session from its journal and keeps
    ...    the configuration it had.
    ${gens} =    Kubectl Should Succeed    get    secret    -n    ${cp-ns}    -l    osvbng.veesix.net/config-instance\=osvbng-cp    -o    name
    Kubectl Should Succeed    delete    pod    -n    ${cp-ns}    osvbng-cp-0    --wait\=true
    Wait Until Keyword Succeeds    90s    2s    Pods Should Be Ready    ${cp-ns}    2
    Stop gNMI Forward
    Start gNMI Forward
    Wait Until Keyword Succeeds    30s    1s
    ...    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    configuration seed ignored
    ${after} =    Kubectl Should Succeed    get    secret    -n    ${cp-ns}    -l    osvbng.veesix.net/config-instance\=osvbng-cp    -o    name
    Should Be Equal    ${after}    ${gens}
    Wait For Subscribers Over gNMI    ${k3s}    ${session-count}
    Wait For State Leaf    ${k3s}    /user-planes/user-plane[name=${logical-up}]/state/associated    True    90s
    Downstream Keeps Arriving

gNMI Behind The Service Requires TLS And Credentials
    [Documentation]    HLM-24: with gnmi.tlsSecretName and
    ...    gnmi.usersSecretName set, the upgraded CP listens on the pod
    ...    address with TLS behind its gNMI Service; a client with the
    ...    CA and a password reads the tree through the Service, a
    ...    plaintext client is refused. The certificate and password are
    ...    made for this run and live only in the lab.
    ${dir} =    Set Variable    ${TEST_LOG_DIR}/${lab-name}-tls
    Remove Directory    ${dir}    recursive=True
    Create Directory    ${dir}
    ${host} =    Set Variable    osvbng-cp-gnmi.${cp-ns}.svc
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 -subj /CN=${host} -addext subjectAltName=DNS:${host} -keyout ${dir}/tls.key -out ${dir}/tls.crt
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${password} =    Generate Random String    24    [LETTERS][NUMBERS]
    Run Process    docker    cp    ${dir}    ${k3s}:/tmp/gnmi-tls
    Kubectl Should Succeed    create    secret    tls    -n    ${cp-ns}    gnmi-tls    --cert\=/tmp/gnmi-tls/tls.crt    --key\=/tmp/gnmi-tls/tls.key
    Kubectl Should Succeed    create    secret    generic    -n    ${cp-ns}    gnmi-users    --from-literal\=users\=lab:${password}
    Helm Should Succeed    upgrade    osvbng-cp    ${repo}/deploy/helm/osvbng-cp    -n    ${cp-ns}
    ...    -f    ${CURDIR}/config/cp-values.yaml    --set-file    config.seed\=${repo}/tests/01-ipoe-punt/config/cp/config.json
    ...    --set    gnmi.tlsSecretName\=gnmi-tls    --set    gnmi.usersSecretName\=gnmi-users    --wait    --timeout    180s
    Wait Until Keyword Succeeds    90s    2s    Pods Should Be Ready    ${cp-ns}    2
    Wait Until Keyword Succeeds    30s    1s
    ...    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    "msg":"gnmi serving","listen":"[::]:9339","tls":true
    ${ip} =    Kubectl Should Succeed    get    svc    -n    ${cp-ns}    osvbng-cp-gnmi    -o    jsonpath={.spec.clusterIP}
    # The Service reaches the new pod once its endpoint is programmed,
    # a moment after the pod reads ready.
    Wait Until Keyword Succeeds    30s    2s    TLS Get Should Answer    ${ip}    ${dir}    ${host}    ${password}
    ${plain} =    Run Process    docker    run    --rm    --network    container:${k3s}
    ...    ghcr.io/openconfig/gnmic:0.49.0    -a    ${ip}:9339    --insecure    --timeout    5s
    ...    -u    lab    -p    ${password}    get    --type    config    --path    /user-planes
    Should Not Be Equal As Integers    ${plain.rc}    0    a plaintext Get was answered: ${plain.stdout}

The Charts Publish As OCI Artifacts
    [Documentation]    HLM-3 (ADR 0008): make helm-push packages both
    ...    charts and pushes them to an OCI registry, a local one here,
    ...    and the UP chart pulled back renders.
    [Teardown]    Run Process    docker    rm    -f    osvbng-oci-check
    Run Process    docker    rm    -f    osvbng-oci-check
    ${run} =    Run Process    docker    run    -d    --rm    --name    osvbng-oci-check    -p    127.0.0.1:15000:5000    registry:2.8.3
    Should Be Equal As Integers    ${run.rc}    0    ${run.stderr}
    Wait Until Keyword Succeeds    20s    1s    Registry Should Answer
    ${push} =    Run Process    make    -C    ${repo}    helm-push    registry\=oci://127.0.0.1:15000/charts    HELM_PUSH_FLAGS\=--plain-http
    Should Be Equal As Integers    ${push.rc}    0    ${push.stdout} ${push.stderr}
    Should Contain    ${push.stdout}${push.stderr}    Pushed: 127.0.0.1:15000/charts/osvbng-cp:
    Should Contain    ${push.stdout}${push.stderr}    Pushed: 127.0.0.1:15000/charts/osvbng-up:
    ${out} =    Helm Should Succeed    template    up-1    oci://127.0.0.1:15000/charts/osvbng-up    --plain-http
    ...    -f    ${repo}/deploy/helm/osvbng-up/ci/lint-values.yaml
    Should Contain    ${out}    kind: DaemonSet

*** Keywords ***
Agent Runs On The Spare CPUs
    [Arguments]    ${spare}
    ${allowed} =    UP Pod Exec Should Succeed    grep Cpus_allowed_list /proc/$(pgrep -o -x osvbng-up)/status | cut -f2
    ${on} =    Expand CPU List    ${allowed}
    Should Be Equal    ${on}    ${spare}    the agent may run on ${allowed}

TLS Get Should Answer
    [Arguments]    ${ip}    ${dir}    ${host}    ${password}
    ${tls} =    Run Process    docker    run    --rm    --network    container:${k3s}    -v    ${dir}:/tls:ro
    ...    ghcr.io/openconfig/gnmic:0.49.0    -a    ${ip}:9339    --tls-ca    /tls/tls.crt    --tls-server-name    ${host}
    ...    -u    lab    -p    ${password}    get    --type    config    --path    /user-planes    -e    json_ietf
    Should Be Equal As Integers    ${tls.rc}    0    TLS Get through the Service failed: ${tls.stdout} ${tls.stderr}
    Should Contain    ${tls.stdout}    ${logical-up}

Registry Should Answer
    ${rc}    ${out} =    Run And Return Rc And Output    curl -fsS http://127.0.0.1:15000/v2/
    Should Be Equal As Integers    ${rc}    0    ${out}

UP Pod
    ${name} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    -l    app.kubernetes.io/name\=osvbng-up
    ...    --field-selector\=status.phase\=Running    -o    jsonpath={.items[0].metadata.name}
    Should Not Be Empty    ${name}    no running UP pod
    RETURN    ${name}

Pod Should Be Running
    [Documentation]    The pod's phase is Running; otherwise its
    ...    description (the events: a claim pending, an image missing)
    ...    is the failure's text.
    [Arguments]    ${ns}    ${pod}
    ${phase} =    Kubectl Should Succeed    get    pod    -n    ${ns}    ${pod}    -o    jsonpath={.status.phase}
    IF    '${phase}' != 'Running'
        ${described} =    Kubectl    describe    pod    -n    ${ns}    ${pod}
        Fail    ${pod} is ${phase}: ${described.stdout}
    END

UP Pod Should Be Running
    ${name} =    UP Pod
    ${ready} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${name}    -o    jsonpath={.status.containerStatuses[0].ready}
    Should Be Equal    ${ready}    true

UP Pod Exec Should Succeed
    [Arguments]    ${command}
    ${up} =    UP Pod
    ${out} =    Kubectl Should Succeed    exec    -n    ${up-ns}    ${up}    --    sh    -c    ${command}
    RETURN    ${out.strip()}

UP Container Restarts
    ${up} =    UP Pod
    ${n} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.status.containerStatuses[0].restartCount}
    RETURN    ${n}

VPP In Pod
    [Arguments]    ${command}
    ${out} =    UP Pod Exec Should Succeed    vppctl -s ${VPPCTL_SOCK} ${command} | tr -d '\\r'
    RETURN    ${out}

VPP PID In Pod
    ${pid} =    UP Pod Exec Should Succeed    pgrep -x vpp_main || pgrep -x vpp
    RETURN    ${pid}

Sessions In Pod Should Be
    [Documentation]    bng_ipoe's sessions in the pool, as tests/01's
    ...    Sessions In VPP reads them.
    [Arguments]    ${expected}
    ${out} =    VPP In Pod    show bng_ipoe sessions
    ${sessions} =    Get Regexp Matches    ${out}    client \\S+ (10\\.1\\.1\\.\\d+)[^\\n]*? vrf \\d+ \\(ipv4-VRF:0\\)    1
    Length Should Be    ${sessions}    ${expected}    bng_ipoe holds ${sessions}

Pod FIB Should Contain
    [Arguments]    ${prefix}
    ${fib} =    VPP In Pod    show ip fib
    Should Contain    ${fib}    ${prefix}

Pods Should Be Ready
    [Documentation]    The namespace holds exactly that many pods, all
    ...    ready.
    [Arguments]    ${ns}    ${expected}
    ${out} =    Kubectl Should Succeed    get    pod    -n    ${ns}    -o    jsonpath={range .items[*]}{.status.containerStatuses[0].ready}{"\\n"}{end}
    ${states} =    Split To Lines    ${out}
    Length Should Be    ${states}    ${expected}
    FOR    ${s}    IN    @{states}
        Should Be Equal    ${s}    true
    END

Wait For Audit Clean In Pod
    Wait Until Keyword Succeeds    90s    1s
    ...    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    "msg":"audit clean"    "logical_up":"${logical-up}"

Downstream Keeps Arriving
    [Documentation]    Blaster's session 1 receives IPv4 from the core
    ...    in the next three seconds: the downstream path through the UP
    ...    is up now, whatever happened to it earlier.
    ${before} =    Session Traffic Field    ${subscribers}    1    downstream-ipv4-rx-packets
    Sleep    3s
    Session Traffic Field Exceeds    ${subscribers}    1    downstream-ipv4-rx-packets    ${before}

Upstream Keeps Arriving
    ${before} =    Session Traffic Field    ${subscribers}    1    upstream-ipv4-rx-packets
    Sleep    3s
    Session Traffic Field Exceeds    ${subscribers}    1    upstream-ipv4-rx-packets    ${before}

Expand CPU List
    [Documentation]    A kernel CPU list ("2,12-14") as a list of
    ...    numbers in text.
    [Arguments]    ${set}
    ${cpus} =    Evaluate    [str(c) for p in $set.split(',') for c in (range(int(p.split('-')[0]), int(p.split('-')[-1]) + 1))]
    RETURN    ${cpus}

Restore The CP
    Kubectl    scale    statefulset    -n    ${cp-ns}    osvbng-cp    --replicas\=1
    Wait Until Keyword Succeeds    90s    2s    Pods Should Be Ready    ${cp-ns}    2
    Stop gNMI Forward
    Start gNMI Forward
    Wait For State Leaf    ${k3s}    /user-planes/user-plane[name=${logical-up}]/state/associated    True    90s

Start gNMI Forward
    [Documentation]    A port-forward inside the k3s node to the CP
    ...    pod's loopback listener, replaced whenever the pod is; gnmic
    ...    and grpcurl join the node's namespace and dial it. A forward
    ...    started while the new pod's listener is still binding exits,
    ...    so the whole start is what retries.
    Wait Until Keyword Succeeds    60s    2s    gNMI Forward Should Answer

gNMI Forward Should Answer
    ${result} =    Run Process    docker    exec    ${k3s}    pgrep    -f    kubectl port-forward
    IF    ${result.rc} != 0
        Run Process    docker    exec    -d    ${k3s}    kubectl    port-forward    -n    ${cp-ns}    pod/osvbng-cp-0
        ...    19339:9339    --address    127.0.0.1
        Sleep    1s
    END
    Get State    ${k3s}    /user-planes

Stop gNMI Forward
    Run Process    docker    exec    ${k3s}    pkill    -f    kubectl port-forward

Deploy K3s Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Deploy Topology    ${lab-file}
    Wait For The Node
    Import Images Into Node    @{images}
    Write Kubeconfig    ${k3s-addr}
    # The namespaces and the node label are the operator's, as
    # deploy/helm/README.md has them: the CP's under Restricted, the
    # UP's under Privileged, the node naming the logical UP it carries.
    Kubectl Should Succeed    create    namespace    ${cp-ns}
    Kubectl Should Succeed    label    namespace    ${cp-ns}    pod-security.kubernetes.io/enforce\=restricted
    Kubectl Should Succeed    create    namespace    ${up-ns}
    Kubectl Should Succeed    label    namespace    ${up-ns}    pod-security.kubernetes.io/enforce\=privileged
    Kubectl Should Succeed    label    node    k3s    osvbng.veesix.net/user-plane\=${logical-up}
    Helm Should Succeed    install    osvbng-cp    ${repo}/deploy/helm/osvbng-cp    -n    ${cp-ns}
    ...    -f    ${CURDIR}/config/cp-values.yaml    --set-file    config.seed\=${repo}/tests/01-ipoe-punt/config/cp/config.json
    ...    --wait    --timeout    180s
    Helm Should Succeed    install    osvbng-up    ${repo}/deploy/helm/osvbng-up    -n    ${up-ns}
    ...    -f    ${CURDIR}/config/up-values.yaml
    Wait Until Keyword Succeeds    120s    2s    UP Pod Should Be Running
    Set Environment Variable    GNMI_ADDR    ${gnmi-forward}
    Start gNMI Forward

Destroy K3s Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${ns}    IN    ${cp-ns}    ${up-ns}
        ${result} =    Run Process    docker    exec    ${k3s}    sh    -c
        ...    for p in $(kubectl get pod -n ${ns} -o name); do echo "-- $p"; kubectl logs -n ${ns} $p; echo "-- $p previous"; kubectl logs -n ${ns} $p --previous; done 2>&1
        ...    stdout=${TEST_LOG_DIR}/${lab-name}-${ns}.log    stderr=STDOUT
    END
    Destroy Topology    ${lab-file}
