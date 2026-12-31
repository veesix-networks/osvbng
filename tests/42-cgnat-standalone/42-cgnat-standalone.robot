# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The standalone CGNAT user plane (ADR 0062 issue 4, vbng #458, point 13;
design/cgnat.md, the fourth section's "The lab"; v0's standalone was a
parsed boolean, defect 16): two user planes under the CGNAT profile (no
bng_ipoe, no bng_pppoe) in one resilience group, each with a routed
inside interface in the instance "inside" towards an aggregation FRR
router and a core interface towards the FRR core; the group advertises
0.0.0.0/0 into the inside instance with its policies (reading 2) and
the pool's outside prefix to the core; the inside instance imports the
default instance's export (ADR 0058) so the leaked default carries the
translated packets out. A Linux host behind agg holds two addresses,
both static mappings of the tree (one pinned to 100.64.0.2 port 2048,
one the allocator's choice); the internet host behind the core answers
its datagrams; the IPFIX collector records the allocations with the
inside instance's name and no session.

The members' VPP starts under the BNG profile at their first sync (ADR
0048 point 9) and the suite restarts the dataplanes once the tree is
committed, the operator's step (tests/19). The cases: the user planes
attach without the session plugins, the verifier's refusals, the pool,
the mappings, the feature on the inside interfaces and the advertised
prefix on both members, the static mapping's state, the host translated
both ways with the pinned block honoured, the allocation records, the
second address on the unpinned mapping, the switchover both ways with
the outside port kept, a removed mapping released and recorded, and a
session plugin never needed.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../frr.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Standalone Lab
Suite Teardown      Destroy Standalone Lab

*** Variables ***
${lab-name}         osvbng-cgnat-standalone
${lab-file}         ${CURDIR}/42-cgnat-standalone.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${agg}              clab-${lab-name}-agg
${core}             clab-${lab-name}-core
# The node is "client", never "host": in a containerlab link endpoint
# "host:ethN" names the box's own namespace, so a node called host
# gets no interface.
${host}             clab-${lab-name}-client
${internet}         clab-${lab-name}-internet
${collector}        clab-${lab-name}-collector
${cover-nodes}      cp up1 up2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${in-up1}           10.20.1.1
${in-up2}           10.20.2.1
${outside}          100.64.0.0/29
${host-a}           10.20.100.10
${host-b}           10.20.100.11
${pinned}           100.64.0.2
${pinned-start}     2048
${pinned-end}       3071
${internet-ip}      10.100.0.2
${UDP_TOOL}         /lib/udp-tool.py
# Not ${COLLECTOR}: Robot's variable names are case-insensitive and
# ${collector} is the container.
${collector-script}    /lib/ipfix-collector.py
${tcp-log}          /tmp/tcp.jsonl
# cgnat-in2out's counter for a source with no mapping on a routed
# interface enabled with drop_unmapped (cgnat.api 1.3), as far as
# "show node counters" prints a reason (it cuts the text at 35
# characters; the pass is "passed, no mapping for the source").
${unmapped-drop}    dropped, no mapping for the source,
${static-a}         /nat/static-mappings/static-mapping[network-instance=inside][inside-address=${host-a}]
${static-b}         /nat/static-mappings/static-mapping[network-instance=inside][inside-address=${host-b}]

*** Test Cases ***
# --- Bootstrap ---

Both User Planes Attach With The BNG Profile First
    [Documentation]    ADR 0048 point 9: a never-synced user plane starts
    ...    its dataplane after its first sync with whatever the tree
    ...    holds, here nothing yet, so both come up as a BNG.
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    bng_ipoe_plugin.so { enable }

Configuration With The CGNAT Profile And Static Mappings Commits Over gNMI
    [Documentation]    CGN-95 (ADR 0062 point 13; design/cgnat.md, the
    ...    fourth section's verifier list): the tree with both user planes
    ...    under profile CGNAT (dataplane-restart, acknowledged), the
    ...    inside instance, the group with its advertised prefix, the pool
    ...    and the two static mappings commits in one Set; a static
    ...    mapping on an address outside the pool's inside prefix, a pin
    ...    on a non-boundary port, a pin on an address the pool excludes
    ...    and an access circuit on a CGNAT user plane's port are each
    ...    refused by name. The group clears promote-on-isolation (ADR
    ...    0067's amendment, point 3), as tests/12, tests/20 and tests/36
    ...    do: the next case kills VPP on both members for the launch
    ...    profile and the cases after it expect up1 active, and the BGP
    ...    flap that follows a VPP kill is a loss the trigger moves the
    ...    group on. tests/43 proves the trigger.
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json    dataplane-restart
    FOR    ${file}    ${want}    IN
    ...    refused-outside.json    in none of pool cgn-sa's inside prefixes
    ...    refused-pin-port.json    is not a block boundary
    ...    refused-pin-address.json    is not a usable address of pool cgn-sa
    ...    refused-circuit.json    profile CGNAT loads no session plugin
        ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/${file}
        Should Not Be Equal As Integers    ${rc}    0    ${file} committed
        Should Contain    ${out}    ${want}    ${file}: ${out}
    END

Both User Planes Restart Without The Session Plugins
    [Documentation]    CGN-95 (ADR 0062 point 13; ADR 0048 point 7): the
    ...    profile is a pending restart on both members; VPP killed comes
    ...    back from a startup.conf with bng_punt, bng_srg, bng_qos and
    ...    cgnat and neither session plugin, the plugin list says so, the
    ...    cgnat-in2out constraint on the missing bng-ipoe-input is a
    ...    warning in VPP's log and not a failure, and the Hello advertises
    ...    no access technology.
    FOR    ${up}    ${name}    IN    ${up1}    up-lab-1    ${up2}    up-lab-2
        Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${name}]/state/pending-dataplane-restart    True
        ${epochs} =    Count Log Lines    ${up}    dataplane epoch started
        Kill VPP    ${up}
        Wait For New Dataplane Epoch    ${up}    ${epochs}    60s
        Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${name}]/state/pending-dataplane-restart    False
        ${conf} =    Docker Exec Should Succeed    ${up}    cat /run/vpp/startup.conf
        Should Not Contain    ${conf}    bng_ipoe_plugin.so    ${up} loads bng_ipoe: ${conf}
        Should Not Contain    ${conf}    bng_pppoe_plugin.so    ${up} loads bng_pppoe: ${conf}
        FOR    ${plugin}    IN    cgnat_plugin.so    bng_qos_plugin.so    bng_srg_plugin.so    bng_punt_plugin.so
            Should Contain    ${conf}    plugin ${plugin} { enable }    ${up} lacks ${plugin}
        END
        Wait Until Keyword Succeeds    30s    2s    Plugins Loaded Should Be Without The Session Plugins    ${up}
        # The arc's warning is a clib_warning on VPP's stderr, which the
        # agent's log carries: "feature node 'bng-ipoe-input' not found
        # (before 'cgnat-in2out', arc 'ip4-unicast')".
        Wait For Log Line    ${up}    vnet_feature_arc_init    30s    bng-ipoe-input
        Wait Until Keyword Succeeds    60s    2s    Capabilities Should Have No Access Technology    ${name}
    END

The Pool, The Mappings And The Advertised Prefix Reach Both Members
    [Documentation]    CGN-95, CGN-16, CGN-17 (ADR 0062 point 13, readings
    ...    1 and 2): both members converge; the pool and both static
    ...    mappings are in both members' dumps, the pinned one as pinned;
    ...    cgnat-in2out runs on each member's inside interface and on
    ...    nothing else; agg's best default comes from up1 with local
    ...    preference 200 and up2's path sits behind at 50; the core's best
    ...    path to the pool's prefix is from up1.
    Wait For Audit Clean    ${cp}    up-lab-1    120s
    Wait For Audit Clean    ${cp}    up-lab-2    120s
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    srg=srg-nat
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    srg=srg-nat
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait For Core BGP Peer Established    ${agg}    ${in-up1}
    Wait For Core BGP Peer Established    ${agg}    ${in-up2}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    CGNAT Mapping Should Hold    ${up}    ${host-a}    1    1    ${pinned}
        Wait Until Keyword Succeeds    30s    2s    CGNAT Mapping Should Hold    ${up}    ${host-b}    1    1
        ${blocks} =    CGNAT Mapping Blocks    ${up}    ${host-a}
        Should Be Equal    ${blocks}    ${{[('${pinned}', ${pinned-start}, ${pinned-end})]}}    the pin was not honoured on ${up}: ${blocks}
        Inside Interface Should Run The Feature    ${up}
    END
    Wait Until Keyword Succeeds    60s    2s    Core Best Path Should Be From    ${agg}    0.0.0.0/0    ${in-up1}
    Core Path Count Should Be    ${agg}    0.0.0.0/0    2
    Core Path From Should Have Local Preference    ${agg}    0.0.0.0/0    ${in-up1}    200
    Core Path From Should Have Local Preference    ${agg}    0.0.0.0/0    ${in-up2}    50
    Wait Until Keyword Succeeds    60s    2s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up1}
    # The hosts' private subnet stays inside: the inside instance's
    # routes are not leaked toward the core.
    Core Path Count Should Be    ${core}    10.20.100.0/24    0

The Static Mapping Is In The Tree's State
    [Documentation]    The static mapping's state carries the block as
    ...    allocated and the user planes it is placed on, both members.
    ${a} =    State Container    ${cp}    ${static-a}/state
    Should Be Equal    ${a}[pool]    cgn-sa    ${a}
    Should Be Equal    ${a}[blocks][block][0][state][outside-address]    ${pinned}    ${a}
    Should Be Equal As Integers    ${a}[blocks][block][0][state][port-start]    ${pinned-start}    ${a}
    Should Be Equal As Integers    ${a}[blocks][block][0][state][port-end]    ${pinned-end}    ${a}
    Should Be Equal    ${{sorted($a['user-planes'])}}    ${{['up-lab-1', 'up-lab-2']}}    ${a}
    ${b} =    State Container    ${cp}    ${static-b}/state
    Should Not Be Equal    ${b}[blocks][block][0][state][outside-address]    ${pinned}    the unpinned mapping took the pinned address: ${b}
    ${state} =    NAT Pool State    ${cp}    cgn-sa
    Should Be Equal As Integers    ${state}[blocks-allocated]    2    ${state}
    Should Be Equal As Integers    ${state}[subscribers]    2    ${state}

# --- Translation ---

The Host Is Translated Both Ways With The Pinned Block Honoured
    [Teardown]    Run Keyword If Test Failed    Dump Switchover State
    [Documentation]    CGN-95 (TR-459.2 3.3.1 without a session; rfc4787
    ...    REQ-1): a datagram from the host's first address reaches the
    ...    internet host from 100.64.0.2 and a port of the pinned block,
    ...    the reply reaches the host (the echo); a TCP connection the
    ...    same; the mapping's counters rise on the active member and
    ...    not on the backup. The backup's count is read before the
    ...    traffic and compared after: on a standing lab (ADR 0063) the
    ...    counter carries what earlier cases and syncs sent.
    ${m2_before} =    CGNAT Mapping For    ${up2}    ${host-a}
    ${handle} =    Start UDP Listener    ${internet}    9000    echo=${True}
    ${text} =    Send UDP    ${host}    ${internet-ip}    9000    40000    bind=${host-a}    wait=5
    ${got} =    Listener Result    ${handle}
    Should Be Equal    ${got}[from]    ${pinned}    the datagram arrived from ${got}
    Should Be True    ${pinned-start} <= ${got}[port] <= ${pinned-end}    the port ${got}[port] is outside the pinned block
    Should Contain    ${text}    "reply_from": "${internet-ip}"    the reply did not reach the host: ${text}
    ${peer} =    TCP Connect    ${host}    ${host-a}    ${internet}    9001
    Should Be Equal    ${peer}[0]    ${pinned}    the TCP connection arrived from ${peer}
    Should Be True    ${pinned-start} <= ${peer}[1] <= ${pinned-end}    the TCP port ${peer}[1] is outside the pinned block
    ${m1} =    CGNAT Mapping For    ${up1}    ${host-a}
    ${m2} =    CGNAT Mapping For    ${up2}    ${host-a}
    Should Be True    ${m1}[in2out] >= 2 and ${m1}[out2in] >= 1    up1 counted ${m1}
    Should Be Equal As Integers    ${m2}[in2out]    ${m2_before}[in2out]    up2 forwarded ${m2}

The Allocation Records Carry The Inside Instance And No Session
    [Documentation]    CGN-76, CGN-78, CGN-88 (rfc8158 4.6.10): the
    ...    collector holds one Port Block Allocation record per static
    ...    mapping with the inside instance "inside" under the Veesix
    ...    element and the block the dump shows; the pinned one's range is
    ...    the pin.
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Allocations    2
    ${recs} =    Collector Allocations
    ${a} =    Evaluate    [r for r in $recs if r['sourceIPv4Address'] == '${host-a}']
    Length Should Be    ${a}    1    ${recs}
    Should Be Equal    ${a}[0][postNATSourceIPv4Address]    ${pinned}    ${a}
    Should Be Equal As Integers    ${a}[0][portRangeStart]    ${pinned-start}    ${a}
    Should Be Equal As Integers    ${a}[0][portRangeEnd]    ${pinned-end}    ${a}
    Should Be Equal    ${a}[0][natInsideNetworkInstance]    inside    ${a}
    Should Be Equal As Integers    ${a}[0][natInstanceID]    1    ${a}
    ${b} =    Evaluate    [r for r in $recs if r['sourceIPv4Address'] == '${host-b}']
    Length Should Be    ${b}    1    ${recs}

A Second Host Address Is Translated On The Unpinned Mapping
    [Documentation]    The host's second address is the unpinned mapping:
    ...    its datagram arrives from that mapping's block, which the
    ...    allocator chose, never from the pinned one.
    ${blocks} =    CGNAT Mapping Blocks    ${up1}    ${host-b}
    ${handle} =    Start UDP Listener    ${internet}    9002
    Send UDP    ${host}    ${internet-ip}    9002    40001    bind=${host-b}
    ${got} =    Listener Result    ${handle}
    Should Be Equal    ${got}[from]    ${blocks}[0][0]    the second address arrived from ${got}, its block is ${blocks}
    Should Be True    ${blocks}[0][1] <= ${got}[port] <= ${blocks}[0][2]    ${got} is outside ${blocks}

# --- Rule 10 ---

A Switchover To up2 Keeps The Translated Source
    [Teardown]    Run Keyword If Test Failed    Dump Switchover State
    [Documentation]    CGN-16, CGN-17, CGN-24, rule 10 (TR-459.2 R-25 to
    ...    R-28; ADR 0062 points 7, 13 and 14; reading 2): the group moved
    ...    to up2 moves agg's best default and the core's path to the pool
    ...    to up2; a UDP flow from the host that ran through up1 continues
    ...    through up2 with the same outside port (the keyed choice over
    ...    the same block and key) and no record is written; the host's
    ...    next datagram is translated by up2.
    ${before} =    Collector Data Record Count
    # The tool paces ten packets a second: 150 seconds, so the flow
    # outlives the switchover and the BGP convergence waited for below
    # (forty seconds was over before agg's best path had moved).
    ${sender} =    Start Process    docker    exec    ${host}    python3    ${UDP_TOOL}    send    --dst    ${internet-ip}    --dport    9003    --sport    40010    --bind    ${host-a}    --count    1500
    Wait Until Keyword Succeeds    10s    1s    Session Port Should Exist    ${up1}    ${host-a}    udp    40010
    ${ports} =    CGNAT Session Ports For    ${up1}    ${host-a}
    ${pair} =    Evaluate    $ports[('udp', 40010)]
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    srg=srg-nat
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    srg=srg-nat
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${agg}    0.0.0.0/0    ${in-up2}
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up2}
    Wait Until Keyword Succeeds    20s    1s    Session Port Should Exist    ${up2}    ${host-a}    udp    40010
    ${ports2} =    CGNAT Session Ports For    ${up2}    ${host-a}
    Should Be Equal    ${{$ports2[('udp', 40010)]}}    ${pair}    up2 gave the flow ${ports2}, up1 had ${pair}
    ${m} =    CGNAT Mapping For    ${up2}    ${host-a}
    Should Be True    ${m}[in2out] >= 1    up2 forwarded nothing: ${m}
    Terminate Process    ${sender}    kill=${True}
    ${after} =    Collector Data Record Count
    Should Be Equal As Integers    ${after}    ${before}    the switchover wrote ${${after} - ${before}} records

A Switchover Back To up1 Keeps It
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    srg=srg-nat
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    srg=srg-nat
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${agg}    0.0.0.0/0    ${in-up1}
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up1}
    # The listener is started once the group and the paths are back,
    # not before: it gives up ten seconds after it starts, and in the
    # 1.2.3 cycle the switchover's own reads took 12.2 s on a busy node,
    # so the datagram was sent to a listener that had already gone.
    ${handle} =    Start UDP Listener    ${internet}    9004
    Send UDP    ${host}    ${internet-ip}    9004    40000    bind=${host-a}
    ${got} =    Listener Result    ${handle}
    Should Be Equal    ${got}[from]    ${pinned}    after the switchover back the datagram arrived from ${got}

# --- The tree drops a mapping ---

A Removed Static Mapping Releases Its Block And Is Recorded
    [Documentation]    TR-459.2 4.1.3 step 5 without a session; rfc8158
    ...    4.6.10 natEvent 17: the tree drops the host's second mapping;
    ...    it leaves both members, the pool's allocation falls to one, the
    ...    collector holds its De-allocation record, and the second
    ...    address's datagrams no longer translate (dropped as unmapped on
    ...    the routed inside interface, the node's counter) while the
    ...    first address still does.
    ${blocks} =    CGNAT Mapping Blocks    ${up1}    ${host-b}
    ${drops} =    VPP Node Counter    ${up1}    cgnat-in2out    ${unmapped-drop}
    Delete CP Path    ${cp}    ${static-b}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s    No CGNAT Mapping For    ${up}    ${host-b}
        CGNAT Mapping Should Hold    ${up}    ${host-a}    1    1    ${pinned}
    END
    Wait Until Keyword Succeeds    30s    1s    Pool Should Have Allocated    1
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Deallocation    ${host-b}    ${blocks}[0]
    ${handle} =    Start UDP Listener    ${internet}    9005    timeout=5
    Send UDP    ${host}    ${internet-ip}    9005    40002    bind=${host-b}
    ${got} =    Listener Result    ${handle}
    Should Be Equal    ${got}[from]    ${None}    the removed mapping's address still translates: ${got}
    ${after} =    VPP Node Counter    ${up1}    cgnat-in2out    ${unmapped-drop}
    ${rows} =    Execute VPP Command    ${up1}    show node counters
    Should Be True    ${after} > ${drops}    the unmapped source was not counted as dropped: ${after} after ${drops}; ${rows}
    ${handle} =    Start UDP Listener    ${internet}    9006
    Send UDP    ${host}    ${internet-ip}    9006    40000    bind=${host-a}
    ${got} =    Listener Result    ${handle}
    Should Be Equal    ${got}[from]    ${pinned}    the pinned mapping stopped translating: ${got}

A Session Plugin Is Never Needed
    [Documentation]    CGN-95 (ADR 0005, ADR 0018): after every case both
    ...    members still run without bng_ipoe and bng_pppoe, advertise no
    ...    access technology, and hold the pool and the mapping; the CP's
    ...    user-plane state shows the profile.
    FOR    ${up}    ${name}    IN    ${up1}    up-lab-1    ${up2}    up-lab-2
        Plugins Loaded Should Be Without The Session Plugins    ${up}
        Capabilities Should Have No Access Technology    ${name}
        CGNAT Mapping Should Hold    ${up}    ${host-a}    1    1    ${pinned}
        State Leaf Should Be    ${cp}    /user-planes/user-plane[name=${name}]/dataplane/state/profile    CGNAT
    END

*** Keywords ***
Deploy Standalone Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}
    Start Process    docker    exec    ${collector}    python3    ${collector-script}    --tcp    4739    --out    ${tcp-log}
    Wait Until Keyword Succeeds    10s    0.5s    Docker Exec Should Succeed    ${collector}    pgrep -f "[i]pfix-collector.py --tcp 4739"

Destroy Standalone Lab
    Run Keyword And Ignore Error    Save Collector Log
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Harvest Coverage    42-cgnat-standalone    ${cover-nodes}

Save Collector Log
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${rc}    ${out} =    Docker Exec    ${collector}    cat ${tcp-log}
    Create File    ${out-dir}/${lab-name}-tcp.jsonl    ${out}

Plugins Loaded Should Be Without The Session Plugins
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show plugins
    Should Contain    ${out}    cgnat_plugin.so    ${up}: ${out}
    Should Contain    ${out}    bng_qos_plugin.so    ${up}: ${out}
    Should Not Contain    ${out}    bng_ipoe_plugin.so    ${up} loaded bng_ipoe
    Should Not Contain    ${out}    bng_pppoe_plugin.so    ${up} loaded bng_pppoe

Capabilities Should Have No Access Technology
    [Documentation]    The Hello of a CGNAT user plane names no access
    ...    technology (no session plugin answered); the association is
    ...    up all the same.
    [Arguments]    ${name}
    ${caps} =    State Container    ${cp}    /user-planes/user-plane[name=${name}]/state/capabilities
    Should Not Be Empty    ${caps}    no capabilities for ${name}
    Should Be Empty    ${{$caps.get('access-technology', [])}}    ${name} advertises ${caps}
    State Leaf Should Be    ${cp}    /user-planes/user-plane[name=${name}]/state/associated    True

Inside Interface Should Run The Feature
    [Documentation]    cgnat-in2out is on the member's inside interface
    ...    (the access port's own interface, the untagged uplink) and not
    ...    on its core interface (design/cgnat.md reading 1).
    [Arguments]    ${up}
    ${inside} =    Execute VPP Command    ${up}    show interface features host-eth1
    Should Contain    ${inside}    cgnat-in2out    ${up}'s inside interface lacks the feature: ${inside}
    ${core} =    Execute VPP Command    ${up}    show interface features host-eth2
    Should Not Contain    ${core}    cgnat-in2out    ${up}'s core interface runs the feature: ${core}

Pool Should Have Allocated
    [Arguments]    ${expected}
    ${state} =    NAT Pool State    ${cp}    cgn-sa
    Should Be Equal As Integers    ${state}[blocks-allocated]    ${expected}    ${state}

Delete CP Path
    [Documentation]    One gNMI Set deleting the path (lib/configure-cp.sh
    ...    --delete).
    [Arguments]    ${cp}    ${path}
    ${result} =    Run Process    ${CONFIGURE_CP}    ${cp}    --delete    ${path}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    gNMI delete of ${path} refused: ${result.stdout}

Send UDP
    [Documentation]    One datagram (or ${count}) from the container's
    ...    stack, the source port and address given, waiting ${wait}
    ...    seconds for a reply when asked (lib/udp-tool.py).
    [Arguments]    ${container}    ${dst}    ${dport}    ${sport}=0    ${bind}=${EMPTY}    ${count}=1    ${wait}=0
    ${src} =    Set Variable If    '${bind}' == ''    ${EMPTY}    --bind ${bind}
    ${reply} =    Set Variable If    ${wait} > 0    --wait-reply ${wait}    ${EMPTY}
    ${text} =    Docker Exec Should Succeed    ${container}
    ...    python3 ${UDP_TOOL} send --dst ${dst} --dport ${dport} --sport ${sport} --count ${count} ${src} ${reply}
    Log    ${text}
    RETURN    ${text}

Start UDP Listener
    [Documentation]    A listener on the internet host's port in the
    ...    background, reporting the first datagram's source or none
    ...    within the timeout; with echo it answers it.
    [Arguments]    ${container}    ${port}    ${timeout}=10    ${echo}=${False}
    # Two branches rather than an empty argument: argparse refuses "".
    IF    ${echo}
        ${handle} =    Start Process    docker    exec    ${container}    python3    ${UDP_TOOL}    listen    --port    ${port}    --timeout    ${timeout}    --echo
    ELSE
        ${handle} =    Start Process    docker    exec    ${container}    python3    ${UDP_TOOL}    listen    --port    ${port}    --timeout    ${timeout}
    END
    Sleep    0.5s    the listener binds its port, which the tool does not say
    RETURN    ${handle}

Listener Result
    [Arguments]    ${handle}
    ${result} =    Wait For Process    ${handle}    timeout=20s
    Should Be Equal As Integers    ${result.rc}    0    the listener failed: ${result.stdout} ${result.stderr}
    Log    ${result.stdout}
    ${got} =    Evaluate    json.loads($result.stdout)    modules=json
    RETURN    ${got}

TCP Connect
    [Documentation]    A TCP connection from the host (bound to one of its
    ...    addresses) to a listener on the internet host; returns the
    ...    peer the listener saw as (address, port).
    [Arguments]    ${from}    ${bind}    ${to}    ${port}
    # No "=" in the snippet: Start Process would read it as a named
    # argument. create_server sets SO_REUSEADDR itself.
    ${server} =    Start Process    docker    exec    ${to}    python3    -c
    ...    import socket; print(*socket.create_server(('', ${port})).accept()[1])
    Sleep    0.5s    the server binds its port, which the snippet does not say
    # The addresses ride on argv: a quoted string inside the snippet
    # would end Docker Exec's own quoting.
    Docker Exec Should Succeed    ${from}    python3 -c "import socket,sys; s=socket.socket(); s.bind((sys.argv[1], 0)); s.settimeout(5); s.connect((sys.argv[2], int(sys.argv[3]))); s.close()" ${bind} ${internet-ip} ${port}
    ${result} =    Wait For Process    ${server}    timeout=20s
    Should Be Equal As Integers    ${result.rc}    0    the TCP listener failed: ${result.stdout} ${result.stderr}
    ${peer} =    Split String    ${result.stdout.strip()}
    RETURN    ${peer}[0]    ${{int($peer[1])}}

Dump Switchover State
    [Documentation]    What the members, agg, the core and the hosts hold
    ...    when a datagram did not arrive: read from the log of a failed
    ...    run.
    FOR    ${up}    IN    ${up1}    ${up2}
        FOR    ${cmd}    IN    show cgnat sessions    show cgnat mappings    show node counters    show ip fib 10.100.0.2    show ip fib 0.0.0.0/0    show ip fib 10.20.100.10    show ip neighbors
            ${out} =    Execute VPP Command    ${up}    ${cmd}
            Log    ${up} ${cmd}: ${out}
        END
        ${rc}    ${out} =    Docker Exec    ${up}    vtysh -c "show ip bgp" -c "show ip bgp vrf inside" -c "show ip route" -c "show ip route vrf inside"
        Log    ${up} frr: ${out}
    END
    ${rc}    ${out} =    Docker Exec    ${agg}    vtysh -c "show ip bgp 0.0.0.0/0" -c "show ip route"; ip route; ip neigh
    Log    agg: ${out}
    ${rc}    ${out} =    Docker Exec    ${core}    vtysh -c "show ip bgp" -c "show ip route"; ip route; ip neigh
    Log    core: ${out}
    ${rc}    ${out} =    Docker Exec    ${internet}    ip route; ip neigh; ping -c 2 -W 1 100.64.0.2
    Log    internet: ${out}
    ${rc}    ${out} =    Docker Exec    ${host}    ip route; ip neigh; ping -c 2 -W 1 10.100.0.2
    Log    client: ${out}

Session Port Should Exist
    [Arguments]    ${up}    ${inside}    ${proto}    ${port}
    ${ports} =    CGNAT Session Ports For    ${up}    ${inside}
    Should Be True    ('${proto}', ${port}) in $ports    ${inside} has no ${proto} ${port} session on ${up}: ${ports}

Collector Messages
    ${rc}    ${out} =    Docker Exec    ${collector}    cat ${tcp-log}
    ${messages} =    Evaluate    [m for m in (json.loads(l) for l in $out.splitlines() if l.strip()) if 'message' in m]    modules=json
    RETURN    ${messages}

Collector Allocations
    ${messages} =    Collector Messages
    ${recs} =    Evaluate    [r for m in $messages for r in m.get('records', []) if r.get('natEvent') == 16]
    RETURN    ${recs}

Collector Should Have Allocations
    [Arguments]    ${at_least}
    ${recs} =    Collector Allocations
    Should Be True    len($recs) >= ${at_least}    ${{len($recs)}} allocation records: ${recs}

Collector Data Record Count
    ${messages} =    Collector Messages
    ${n} =    Evaluate    sum(len(m.get('records', [])) for m in $messages)
    RETURN    ${n}

Collector Should Have Deallocation
    [Arguments]    ${inside}    ${block}
    ${messages} =    Collector Messages
    ${recs} =    Evaluate    [r for m in $messages for r in m.get('records', []) if r.get('natEvent') == 17 and r.get('sourceIPv4Address') == '${inside}']
    Should Not Be Empty    ${recs}    no de-allocation record for ${inside}
    Should Be Equal    ${recs}[0][postNATSourceIPv4Address]    ${block}[0]    ${recs}
    Should Be Equal As Integers    ${recs}[0][portRangeStart]    ${block}[1]    ${recs}
    Should Be Equal    ${recs}[0][natInsideNetworkInstance]    inside    ${recs}
