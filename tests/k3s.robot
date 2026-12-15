# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       A k3s node in containerlab and the charts on it
...                 (tests/21-k3s-install, tests/23-hw-x520): kubectl
...                 inside the node, the host's helm against its API
...                 server, pod logs. A suite sets ${k3s} (the node's
...                 container) and, once its node is up, ${kubeconfig}.
Library             OperatingSystem
Library             String
Library             Process

*** Keywords ***
Kubectl
    [Documentation]    kubectl inside the k3s node; arguments pass as a
    ...    list, so no shell quoting stands between Robot and kubectl.
    [Arguments]    @{args}
    ${result} =    Run Process    docker    exec    ${k3s}    kubectl    @{args}
    RETURN    ${result}

Kubectl Should Succeed
    [Arguments]    @{args}
    ${result} =    Kubectl    @{args}
    Should Be Equal As Integers    ${result.rc}    0    kubectl ${args}: ${result.stdout} ${result.stderr}
    RETURN    ${result.stdout}

Helm Should Succeed
    [Documentation]    The host's helm against the node's API server,
    ...    the charts from this tree.
    [Arguments]    @{args}
    ${result} =    Run Process    helm    @{args}    env:KUBECONFIG=${kubeconfig}
    Should Be Equal As Integers    ${result.rc}    0    helm ${args}: ${result.stdout} ${result.stderr}
    RETURN    ${result.stdout}

Write Kubeconfig
    [Documentation]    The node's kubeconfig for the host's helm, its
    ...    server at the node's management address.
    [Arguments]    ${address}
    Create Directory    ${TEST_LOG_DIR}
    ${path} =    Set Variable    ${TEST_LOG_DIR}/${lab-name}.kubeconfig
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${k3s} cat /etc/rancher/k3s/k3s.yaml | sed 's/127.0.0.1/${address}/' > ${path}
    Should Be Equal As Integers    ${rc}    0    ${out}
    Set Suite Variable    ${kubeconfig}    ${path}

Import Images Into Node
    [Documentation]    The lab images into the node's containerd, as an
    ...    air-gapped site loads them (ADR 0008); the charts pull
    ...    IfNotPresent.
    [Arguments]    @{images}
    FOR    ${image}    IN    @{images}
        ${rc}    ${out} =    Run And Return Rc And Output
        ...    docker save ${image} | docker exec -i ${k3s} ctr -n k8s.io images import -
        Should Be Equal As Integers    ${rc}    0    import of ${image}: ${out}
    END

Pod Log Count
    [Arguments]    ${ns}    ${pod}    ${pattern}
    ${log} =    Kubectl Should Succeed    logs    -n    ${ns}    ${pod}
    # A lambda: Robot's variables are not visible inside a generator.
    ${n} =    Evaluate    (lambda ls, p: sum(1 for l in ls if p in l))($log.splitlines(), $pattern)
    RETURN    ${n}

Pod Log Count Exceeds
    [Arguments]    ${ns}    ${pod}    ${pattern}    ${previous}
    ${n} =    Pod Log Count    ${ns}    ${pod}    ${pattern}
    Should Be True    ${n} > ${previous}    no new "${pattern}" in ${pod} (still ${n})

Pod Log Should Contain
    [Documentation]    A line with the pattern, and the second string
    ...    on the same line when given.
    [Arguments]    ${ns}    ${pod}    ${pattern}    ${also}=${EMPTY}
    ${log} =    Kubectl Should Succeed    logs    -n    ${ns}    ${pod}
    ${hit} =    Evaluate    (lambda ls, p, a: any(p in l and a in l for l in ls))($log.splitlines(), $pattern, $also)
    Should Be True    ${hit}    no "${pattern}" ${also} in ${pod}'s log

Pod Last Log Line
    [Documentation]    The most recent line of the pod's log with the
    ...    pattern, empty when none.
    [Arguments]    ${ns}    ${pod}    ${pattern}
    ${log} =    Kubectl Should Succeed    logs    -n    ${ns}    ${pod}
    ${line} =    Evaluate    (lambda ls, p: next((l for l in reversed(ls) if p in l), ''))($log.splitlines(), $pattern)
    RETURN    ${line}

Pod Log Should Not Contain
    [Arguments]    ${ns}    ${pod}    ${pattern}
    ${log} =    Kubectl Should Succeed    logs    -n    ${ns}    ${pod}
    Should Not Contain    ${log}    ${pattern}

Node Should Offer
    [Arguments]    ${resource}
    ${alloc} =    Kubectl Should Succeed    get    node    k3s    -o    jsonpath={.status.allocatable}
    Should Contain    ${alloc}    "${resource}"

Wait For The Node
    [Documentation]    The node Ready, Multus's DaemonSet rolled out and
    ...    its CNI configuration written, the NAD CRD established, and
    ...    the device plugin's resources allocatable: the UP's pod
    ...    created before Multus is in the chain gets no attachments.
    Wait Until Keyword Succeeds    120s    2s    Kubectl Should Succeed    wait    --for\=condition\=Ready    node/k3s    --timeout\=1s
    Wait Until Keyword Succeeds    180s    2s    Kubectl Should Succeed    rollout    status    -n    kube-system    daemonset/multus    --timeout\=1s
    Wait Until Keyword Succeeds    60s    2s    Kubectl Should Succeed    wait    --for\=condition\=Established    crd/network-attachment-definitions.k8s.cni.cncf.io    --timeout\=1s
    Wait Until Keyword Succeeds    120s    2s    Node Should Offer    devic.es/vhost-net

# The pod-side keywords of the k3s suites (tests/21, tests/65). They
# read the suite's ${k3s}, ${cp-ns}, ${up-ns} and ${logical-up}.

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

VPP In Pod
    [Arguments]    ${command}
    ${out} =    UP Pod Exec Should Succeed    vppctl -s ${VPPCTL_SOCK} ${command} | tr -d '\\r'
    RETURN    ${out}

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

Wait For Audit Clean In Pod
    Wait Until Keyword Succeeds    90s    1s
    ...    Pod Log Should Contain    ${cp-ns}    osvbng-cp-0    "msg":"audit clean"    "logical_up":"${logical-up}"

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
