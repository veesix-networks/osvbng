# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       What the hardware suites share (tests/23-hw-x520,
...                 tests/44-hw-mlx5; ADR 0052, ADR 0053): commands on
...                 the host as root, VPP's counters for a port and its
...                 sub-interfaces, the timed move of a two-member
...                 group with its loss bound, and up1 as a pod of the
...                 osvbng-up chart on the suite's k3s node (the device
...                 plugin, the release, the pod and its logs). The
...                 keywords read the suite's own variables: ${cp},
...                 ${core}, ${subscribers}, ${pool}, ${move-budget},
...                 ${session-count}, @{families}, and for the pod
...                 ${k3s}, ${up-ns}, ${up1}, ${up2} and ${lab-name}.
...                 Each host's plumbing stays with its suite
...                 (tests/lib/hw-x520.sh, tests/lib/hw-mlx5.sh).
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            common.robot
Resource            osvbng.robot
Resource            bngblaster.robot
Resource            frr.robot
Resource            k3s.robot

*** Keywords ***
UP Pod
    ${name} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    -l    app.kubernetes.io/name\=osvbng-up
    ...    --field-selector\=status.phase\=Running    -o    jsonpath={.items[0].metadata.name}
    Should Not Be Empty    ${name}    no running UP pod
    RETURN    ${name}

UP Pod Should Be Running
    ${name} =    UP Pod
    ${ready} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${name}    -o    jsonpath={.status.containerStatuses[0].ready}
    Should Be Equal    ${ready}    true

UP Pods Should Be Gone
    ${out} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    -o    name
    Should Be Empty    ${out}

Apply Device Plugin
    [Documentation]    deploy/helm/prerequisites/sriov-device-plugin.yaml
    ...    as shipped, the lab's selectors over its ConfigMap (a file of
    ...    the suite's config/k3s), and the plugin restarted to read the
    ...    node again (it reads devices only at its start).
    [Arguments]    ${selectors}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -i ${k3s} kubectl apply -f - < ${CURDIR}/../deploy/helm/prerequisites/sriov-device-plugin.yaml
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -i ${k3s} kubectl apply -f - < ${selectors}
    Should Be Equal As Integers    ${rc}    0    ${out}
    Kubectl Should Succeed    rollout    restart    -n    kube-system    daemonset/kube-sriov-device-plugin
    Wait Until Keyword Succeeds    180s    2s    Kubectl Should Succeed    rollout    status    -n    kube-system
    ...    daemonset/kube-sriov-device-plugin    --timeout\=1s
    Wait Until Keyword Succeeds    120s    2s    Node Should Offer    veesix.net/access0

Install UP Release
    [Documentation]    The osvbng-up chart from this tree with the
    ...    suite's values, waited for until its pod is ready.
    [Arguments]    ${values}
    Helm Should Succeed    install    osvbng-up    ${CURDIR}/../deploy/helm/osvbng-up    -n    ${up-ns}
    ...    -f    ${values}
    Wait Until Keyword Succeeds    180s    2s    UP Pod Should Be Running

Save UP Pod Logs
    [Documentation]    up1's pod logs (this life and the last) and the
    ...    device plugin's, before the pod or the node goes.
    [Arguments]    ${tag}
    Create Directory    ${TEST_LOG_DIR}
    # VPP's own log (the dpdk plugin's restarts and refusals), which
    # neither the pod's nor docker's log carries in full.
    FOR    ${name}    ${up}    IN    up1    ${up1}    up2    ${up2}
        ${log} =    Execute VPP Command    ${up}    show logging
        Create File    ${TEST_LOG_DIR}/${lab-name}-vpp-${name}-${tag}.log    ${log}
    END
    Run Process    docker    exec    ${k3s}    sh    -c
    ...    for p in $(kubectl get pod -n ${up-ns} -o name); do echo "-- $p"; kubectl logs -n ${up-ns} $p; echo "-- $p previous"; kubectl logs -n ${up-ns} $p --previous; done; echo "-- sriov device plugin"; kubectl logs -n kube-system daemonset/kube-sriov-device-plugin
    ...    stdout=${TEST_LOG_DIR}/${lab-name}-pods-${tag}.log    stderr=STDOUT

Host Should Succeed
    [Documentation]    A command on the host as root (sysfs reads, the
    ...    NIC's plumbing); its output, stripped.
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    sudo sh -c '${command}'
    Should Be Equal As Integers    ${rc}    0    ${command}: ${out}
    RETURN    ${out.strip()}

Interface RX
    [Documentation]    An interface's received packets as VPP counts
    ...    them, 0 before the first.
    [Arguments]    ${up}    ${interface}
    ${out} =    Execute VPP Command    ${up}    show interface ${interface}
    ${m} =    Get Regexp Matches    ${out}    rx packets\\s+(\\d+)    1
    IF    not $m    RETURN    ${0}
    ${n} =    Convert To Integer    ${m}[0]
    RETURN    ${n}

Interface RX Should Reach
    [Arguments]    ${up}    ${interface}    ${expected}
    ${n} =    Interface RX    ${up}    ${interface}
    Should Be True    ${n} >= ${expected}    ${interface} on ${up} received ${n}, wanted ${expected}

VPP Hardware Should Show
    [Arguments]    ${up}    ${interface}    ${text}
    ${hw} =    Execute VPP Command    ${up}    show hardware-interfaces ${interface}
    Should Contain    ${hw}    ${text}
    RETURN    ${hw}

Downstream Keeps Arriving
    [Documentation]    Blaster's session 1 receives IPv4 from the core in
    ...    the next three seconds.
    ${before} =    Session Traffic Field    ${subscribers}    1    downstream-ipv4-rx-packets
    Sleep    3s
    Session Traffic Field Exceeds    ${subscribers}    1    downstream-ipv4-rx-packets    ${before}

Upstream Keeps Arriving
    [Documentation]    Blaster's network side receives session 1's IPv4
    ...    in the next three seconds: the active member took it from the
    ...    virtual MAC.
    ${before} =    Session Traffic Field    ${subscribers}    1    upstream-ipv4-rx-packets
    Sleep    3s
    Session Traffic Field Exceeds    ${subscribers}    1    upstream-ipv4-rx-packets    ${before}

Activate Member And Time The Move
    [Documentation]    tests/03's move, on hardware: commits the
    ...    group's new active in the background, and from the instant
    ...    bng_srg on that member holds the group active asserts the
    ...    upstream counted on it within a second and the core's best
    ...    path and the downstream on it within the move budget.
    [Arguments]    ${up}    ${config}    ${member}
    ${rx0} =    IPoE Sessions RX Packets    ${up}
    ${tx0} =    IPoE Sessions TX Packets    ${up}
    ${set} =    Start Process    ${CONFIGURE_CP}    ${cp}    ${config}    stderr=STDOUT
    Wait Until Keyword Succeeds    30s    0.2s
    ...    SRG State In VPP Should Be    ${up}    active
    ${t0} =    Evaluate    time.time()    modules=time
    ${result} =    Wait For Process    ${set}    timeout=60s
    Should Be Equal As Integers    ${result.rc}    0    gNMI Set refused: ${result.stdout}
    Wait Until Keyword Succeeds    10s    0.1s
    ...    IPoE Sessions RX Packets Exceed    ${up}    ${rx0}
    ${elapsed} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    10.254.0.${member}
    ${converged} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    IPoE Sessions TX Packets Exceed    ${up}    ${tx0}
    ${downstream} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Log    upstream on ${up} after ${elapsed}s, the core's best path after ${converged}s, downstream after ${downstream}s    console=yes
    Should Be True    ${elapsed} <= 1.0    the upstream reached ${up} ${elapsed}s after activation
    Should Be True    ${converged} <= ${move-budget}    the core's best path moved ${converged}s after activation
    Should Be True    ${downstream} <= ${move-budget}    the downstream reached ${up} ${downstream}s after activation

Loss Of Every Session
    [Documentation]    bngblaster's sequence gaps per session in both
    ...    directions, the baseline a move is measured against.
    ${up} =    Create List
    ${down} =    Create List
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        FOR    ${family}    IN    @{families}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-${family}-loss
            Append To List    ${up}    ${loss}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-${family}-loss
            Append To List    ${down}    ${loss}
        END
    END
    RETURN    ${up}    ${down}

Loss Since The Move Should Be Within A Second
    [Documentation]    Each flow runs at 10 pps; the gaps counted since
    ...    the baseline bound the outage each subscriber saw.
    [Arguments]    ${upstream}    ${downstream}
    ${i} =    Set Variable    ${0}
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        FOR    ${family}    IN    @{families}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-${family}-loss
            ${delta-up} =    Evaluate    ${loss} - $upstream[${i}]
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-${family}-loss
            ${delta-down} =    Evaluate    ${loss} - $downstream[${i}]
            Log    session ${id} ${family} lost ${delta-up} upstream and ${delta-down} downstream packets    console=yes
            Should Be True    ${delta-up} <= 10    session ${id}'s ${family} upstream was down for more than a second (${delta-up} lost)
            Should Be True    ${delta-down} <= 10    session ${id}'s ${family} downstream was down for more than a second (${delta-down} lost)
            ${i} =    Evaluate    ${i} + 1
        END
    END
