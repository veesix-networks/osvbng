# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
An aggregated port under Kubernetes (ADR 0111 amendment of 2026-12-15,
design/port-aggregation.md, ledger AGG-20): tests/21's k3s node and
the two charts, with the user plane's values giving each port two of
the node's kernel devices as members. Multus moves all four into the
pod, the driver aggregates each role's two, and LACP is agreed with a
kernel bond at the far end of both ports, as in tests/61. What an
install is otherwise, and what an aggregate does when a member is
lost, are tests/21's and tests/61's cases and are not repeated here.

The CP's gNMI listener is on the pod's loopback (ADR 0050 point 12);
the suite reaches it through a port-forward inside the k3s node.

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

Suite Setup         Deploy K3s Lag Lab
Suite Teardown      Destroy K3s Lag Lab

*** Variables ***
${lab-name}         osvbng-k3s-lag
${lab-file}         ${CURDIR}/65-k3s-lag.clab.yml
${k3s}              clab-${lab-name}-k3s
${k3s-addr}         172.31.100.240
${sw}               clab-${lab-name}-sw
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${repo}             ${CURDIR}/../..
${cp-ns}            osvbng-cp
${up-ns}            osvbng-up
${logical-up}       up-lab-1
${gnmi-forward}     127.0.0.1:19339
${session-count}    1
${ports}            /user-planes/user-plane[name=up-lab-1]/ports
@{images}           osvbng-dev:latest    osvbng-up:local    redis:7-alpine

*** Test Cases ***
Each Member Is An Attachment And The Role Binds Them In Order
    [Documentation]    AGG-20: the chart rendered one host-device
    ...    attachment per member, Multus moved the node's four devices
    ...    into the pod as <role>-<n>, and the driver's binding of each
    ...    role is its members joined in the values' order.
    ${nads} =    Kubectl Should Succeed    get    network-attachment-definitions    -n    ${up-ns}    -o    jsonpath={.items[*].metadata.name}
    FOR    ${name}    IN    osvbng-up-access0-0    osvbng-up-access0-1    osvbng-up-core0-0    osvbng-up-core0-1
        Should Contain    ${nads}    ${name}
    END
    ${bindings} =    UP Pod Exec Should Succeed    printenv OSVBNG_HOST_PORTS
    Should Be Equal    ${bindings}    access0-0+access0-1:access0;core0-0+core0-1:core0
    ${links} =    UP Pod Exec Should Succeed    ls /sys/class/net
    FOR    ${name}    IN    access0-0    access0-1    core0-0    core0-1
        Should Contain    ${links}    ${name}
    END

Each Role Is One Aggregated Port Without Privilege
    [Documentation]    AGG-2, AGG-3: VPP in the pod holds a bond per
    ...    role with its two members, made by a container that is not
    ...    privileged and holds the chart's four capabilities.
    Wait For Audit Clean In Pod
    ${bonds} =    VPP In Pod    show bond details
    FOR    ${role}    IN    access0    core0
        Should Match Regexp    ${bonds}    mode: lacp\\n\\s+load balance: l34\\n\\s+number of active members: \\d(\\n\\s+${role}-m\\d)*\\n\\s+number of members: 2\\n\\s+${role}-m0\\n\\s+${role}-m1
    END
    ${up} =    UP Pod
    ${privileged} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].securityContext.privileged}
    Should Be Empty    ${privileged}
    ${caps} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${up}    -o    jsonpath={.spec.containers[0].securityContext.capabilities.add}
    Should Be Equal    ${caps}    ["NET_ADMIN","SYS_ADMIN","IPC_LOCK","SYS_NICE"]

Both Members Of Each Port Agree LACP With The Kernel's Bond
    [Documentation]    AGG-8, AGG-11: every member is in its aggregate
    ...    and names the far end's kernel bond as its partner, and the
    ...    port's link is up.
    FOR    ${port}    ${peer}    IN    access0    ${sw}    core0    ${core}
        ${peermac} =    Docker Exec Should Succeed    ${peer}    cat /sys/class/net/bond0/address
        FOR    ${index}    IN    0    1
            Wait For State Leaf    ${k3s}    ${ports}/port[name=${port}]/aggregation/members/member[index=${index}]/state/in-aggregate    True    60s
            State Leaf Should Be    ${k3s}    ${ports}/port[name=${port}]/aggregation/members/member[index=${index}]/state/partner-system-id    ${peermac.strip()}
        END
        Wait For State Leaf    ${k3s}    ${ports}/port[name=${port}]/state/link-up    True
    END

The Routing Stack Runs Over The Aggregated Core Port
    [Documentation]    AGG-13 in the pod: OSPF and iBGP to the core
    ...    across core0 and the pool at the core.
    Wait For OSPF Full Neighbors On Core    ${core}    1
    Wait For Core BGP Peer Established    ${core}    10.254.0.1
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Route Should Be Via    ${core}    10.1.1.0/24    10.100.1.1
    Wait Until Keyword Succeeds    30s    1s    Pod FIB Should Contain    10.100.0.0/24

A Subscriber Comes Online And Forwards Over The Aggregates
    [Documentation]    AGG-2: blaster's dual-stack session through the
    ...    access switch's bond, programmed in the pod, with its flows
    ...    verified both ways.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait Until Keyword Succeeds    45s    1s    Sessions In Pod Should Be    ${session-count}
    Wait For Stream Flows Verified    ${subscribers}    2
    Every Stream Flow Moves    ${subscribers}    2

A Member Lost Leaves The Port Up And The Subscriber Online
    [Documentation]    AGG-7 in the pod: one link of access0 down at
    ...    the switch, the member leaves, the port stays up and the
    ...    flows move on the other; the link back, the member returns.
    [Teardown]    Docker Exec    ${sw}    ip link set eth1 up
    ${flapped} =    Sessions Flapped    ${subscribers}
    Docker Exec Should Succeed    ${sw}    ip link set eth1 down
    Wait For State Leaf    ${k3s}    ${ports}/port[name=access0]/aggregation/members/member[index=0]/state/in-aggregate    False
    State Leaf Should Be    ${k3s}    ${ports}/port[name=access0]/state/link-up    True
    Every Stream Flow Moves    ${subscribers}    2
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    Docker Exec Should Succeed    ${sw}    ip link set eth1 up
    Wait For State Leaf    ${k3s}    ${ports}/port[name=access0]/aggregation/members/member[index=0]/state/in-aggregate    True

*** Keywords ***
Deploy K3s Lag Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}
        Set Environment Variable    GNMI_ADDR    ${gnmi-forward}
        Write Kubeconfig    ${k3s-addr}
        Start gNMI Forward
        RETURN
    END
    Deploy Topology    ${lab-file}
    Wait For The Node
    Import Images Into Node    @{images}
    Write Kubeconfig    ${k3s-addr}
    # The namespaces and the node label are the operator's, as
    # deploy/helm/README.md has them.
    Kubectl Should Succeed    create    namespace    ${cp-ns}
    Kubectl Should Succeed    label    namespace    ${cp-ns}    pod-security.kubernetes.io/enforce\=restricted
    Kubectl Should Succeed    create    namespace    ${up-ns}
    Kubectl Should Succeed    label    namespace    ${up-ns}    pod-security.kubernetes.io/enforce\=privileged
    Kubectl Should Succeed    label    node    k3s    osvbng.veesix.net/user-plane\=${logical-up}
    Helm Should Succeed    install    osvbng-cp    ${repo}/deploy/helm/osvbng-cp    -n    ${cp-ns}
    ...    -f    ${repo}/tests/21-k3s-install/config/cp-values.yaml    --set-file    config.seed\=${repo}/tests/61-port-aggregation/config/cp/config.json
    ...    --wait    --timeout    180s
    Helm Should Succeed    install    osvbng-up    ${repo}/deploy/helm/osvbng-up    -n    ${up-ns}
    ...    -f    ${CURDIR}/config/up-values.yaml
    Wait Until Keyword Succeeds    120s    2s    UP Pod Should Be Running
    Set Environment Variable    GNMI_ADDR    ${gnmi-forward}
    Start gNMI Forward

Destroy K3s Lag Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${ns}    IN    ${cp-ns}    ${up-ns}
        ${result} =    Run Process    docker    exec    ${k3s}    sh    -c
        ...    for p in $(kubectl get pod -n ${ns} -o name); do echo "-- $p"; kubectl logs -n ${ns} $p; echo "-- $p previous"; kubectl logs -n ${ns} $p --previous; done 2>&1
        ...    stdout=${TEST_LOG_DIR}/${lab-name}-${ns}.log    stderr=STDOUT
    END
    Destroy Topology    ${lab-file}
