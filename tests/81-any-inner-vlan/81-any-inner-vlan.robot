# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
One circuit for every C-VLAN of an S-VLAN (osvbng #867, ADR 0129,
research/any-inner-vlan.md): the access network of an ISP that gives each
home a C-VLAN of its own, on a pair of user planes. Twenty IPoE homes are
on S-VLAN 200 and twenty PPPoE homes on S-VLAN 300, each S-VLAN one
circuit whose inner tag is any, so no home is configured. S-VLAN 300's
outer tag is 0x88a8, the default, and the others' 0x8100. Beside them
are the shapes a circuit had already, which must be as they were: two
exact tags (one C-VLAN of S-VLAN 200 with a circuit of its own), a
single tag and no tag.

One bngblaster run spans the suite with six flows a home: no session may
flap across a switchover each way, a VPP that is killed and a control
plane that restarts, and a home's flows are verified by content, so a
frame that reached another home fails it. What blaster does not do is
the scripted client's (tests/lib/line-probe.py): two homes with one MAC,
and a home that sends on its neighbour's C-VLAN.

The RA interval is 6 s and the Router Lifetime 18 s, so the case that
watches the RAs passes the first lifetime several times over: at the
defaults that is the half hour after which IPv6 would stop.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../dhcpclient.robot
Resource            ../frr.robot
Resource            ../gnmi.robot

Suite Setup         Deploy The Access Network
Suite Teardown      Destroy The Access Network

*** Variables ***
${lab-name}         osvbng-any-inner-vlan
${lab-file}         ${CURDIR}/81-any-inner-vlan.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${virtual-mac}      02:00:5e:00:01:01
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# 20 IPoE and 20 PPPoE homes on the two circuits of any C-VLAN, and one
# home each on two exact tags, a single tag and no tag.
${homes}            43
${ipoe-homes}       23
${ppp-homes}        20
${flows}            6
# Two homes with one MAC, on C-VLANs 40 and 41 of S-VLAN 200.
${clone-mac}        02:c1:00:00:00:01
${far-end}          10.100.0.1
${capture-file}     ${TEST_LOG_DIR}/osvbng-any-inner-vlan-login.txt

*** Test Cases ***
# --- One circuit an S-VLAN, no home configured ---

The Pair Converges On Five Circuits
    [Documentation]    Five circuits for forty-three homes. Both user
    ...    planes say they hold a session to its access line
    ...    (Capabilities.any_inner_vlan, contract v0.31).
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Wait For Member Ready    ${cp}    up-lab-1
    Wait For Member Ready    ${cp}    up-lab-2

Every Home Comes Online And Its C-VLAN Is Learned
    [Documentation]    AIV-1, AIV-2: each home of the two circuits logs
    ...    in from the first frame on its C-VLAN, is a session of its
    ...    own on both members, and its flows are verified both ways in
    ...    IPv4, IPv6 and its delegated prefix. The name of a session on
    ...    such a circuit holds its C-VLAN, and twenty homes are twenty
    ...    C-VLANs. What the access network is sent meanwhile is kept for
    ...    the next case.
    ${capture} =    Start Bridge Capture    ${bridge}    ether src ${virtual-mac}    ${capture-file}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${homes}
    ${login} =    Stop Bridge Capture    ${capture}    ${bridge}    ${capture-file}
    Set Suite Variable    ${login}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait For Sessions In VPP    ${up}    ${ipoe-homes}
        Wait For IPv6 Sessions In VPP    ${up}    ${ipoe-homes}
        Wait For PPPoE Sessions In VPP    ${up}    ${ppp-homes}
    END
    Wait For Traffic Flowing    ${subscribers}    ${homes}    flows=${flows}
    Wait For Subscribers Over gNMI    ${cp}    ${homes}
    ${entries} =    Subscribers Over gNMI    ${cp}
    FOR    ${circuit}    IN    olt-ipoe    olt-ppp
        ${lines} =    Evaluate    sorted(int(e['id'].split('@')[1].split('-')[0]) for e in $entries if e['id'].startswith('sess-${circuit}@'))
        ${want} =    Evaluate    list(range(10, 30))
        Should Be Equal    ${lines}    ${want}    the C-VLANs learned on ${circuit}
        ${held} =    Evaluate    sum(1 for e in $entries if e['state'].get('circuit') == '${circuit}')
        Should Be Equal As Integers    ${held}    20
    END

Every Answer Is Behind The Circuit's Own Outer Tag
    [Documentation]    TR-459 R-139: every frame to an S-VLAN has the
    ...    outer tag type its circuit has, the control plane's PADO, PADS,
    ...    LCP and DHCP as well as the sessions' packets. Blaster takes a
    ...    frame whatever the type, an access node need not.
    ${sent} =    Evaluate    [(re.search(r'\\((0x[0-9a-f]{4})\\)', l)[1], re.search(r'vlan (\\d+)', l)[1], 'PADO' in l or 'PADS' in l or 'LCP' in l or 'BOOTP' in l) for l in $login.splitlines() if ' vlan ' in l]    modules=re
    ${types} =    Evaluate    {v: sorted({t for t, w, _ in $sent if w == v}) for v in ('200', '300', '400')}
    ${want} =    Evaluate    {'200': ['0x8100'], '300': ['0x88a8'], '400': ['0x8100']}
    Should Be Equal    ${types}    ${want}
    ${answers} =    Evaluate    sum(1 for _, v, a in $sent if v == '300' and a)
    Should Be True    ${answers} >= 60    ${answers} answers of the control plane seen on S-VLAN 300

A Circuit With Exact Tags, A Single Tag Or None Keeps Its Home
    [Documentation]    AIV-10: the shapes a circuit had before, on the
    ...    same port at the same time. The C-VLAN that has a circuit of
    ...    its own is on that circuit and not on the one that matches
    ...    any, its neighbours on the same S-VLAN. The names are what
    ...    they were: the circuit and the MAC.
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    FOR    ${circuit}    IN    own-line    one-tag    untagged
        ${on} =    Evaluate    [i for i in $ids if re.fullmatch('sess-${circuit}-[0-9a-f]{12}', i)]    modules=re
        Length Should Be    ${on}    1    sessions of ${circuit}: ${ids}
    END

Every Flow Of Every Home Moves With No Loss
    [Documentation]    AIV-2: three families both ways for each of the
    ...    forty-three, with nothing lost over ten seconds: no home's
    ...    frame is on another's tag.
    ${before} =    Loss Of Every Home
    Every Session Flow Moves    ${subscribers}    ${homes}    window=10s
    ${after} =    Loss Of Every Home
    Lists Should Be Equal    ${before}    ${after}    packets were lost at rest

Every Home Has Its Own Rate And Its Own Counters
    [Documentation]    The services of one circuit are each home's: a
    ...    policer each way on every session of both circuits, and the
    ...    counters accounting reads, moving for each.
    ${ipoe} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    ${ppp} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    FOR    ${shown}    ${count}    IN    ${ipoe}    ${ipoe-homes}    ${ppp}    ${ppp-homes}
        ${rated} =    Evaluate    len(re.findall(r'up policer', $shown))    modules=re
        Should Be Equal As Integers    ${rated}    ${count}    ${rated} sessions with a policer of their own, want ${count}
    END
    Wait Until Keyword Succeeds    30s    2s    Every Home Is Counted

# --- Two homes with one MAC ---

One MAC On Two C-VLANs Is Two Homes
    [Documentation]    AIV-1, AIV-3: cloned routers, or a copied MAC. Each
    ...    gets an address of its own, holds it at once with the other,
    ...    and every echo reply comes back on its own C-VLAN.
    The Clones Log In
    Should Not Be Equal    ${clone-a}    ${clone-b}    two homes were given one address
    ${both} =    Evaluate    ${ipoe-homes} + 2
    Wait For Sessions In VPP    ${up1}    ${both}
    Wait For Sessions In VPP    ${up2}    ${both}
    Both Clones Reach The Core

A Home That Sends On Its Neighbour's C-VLAN Is Dropped And Counted
    [Documentation]    AIV-3 (TR-101 3.8.3; TR-459 6.8.1.5): the address
    ...    and the MAC are a session's, the C-VLAN is not. Nothing is
    ...    answered on either line, the drop is counted by its name, and
    ...    the home whose address it was goes on.
    ${dropped0} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    wrong_line
    ${spoof} =    Line Ping    line41    ${clone-mac}    ${clone-a}
    Should Be Equal As Integers    ${spoof}[replies]    0    a home reached the core as its neighbour
    ${dropped} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    wrong_line
    ${n} =    Evaluate    ${dropped} - ${dropped0}
    Should Be Equal As Integers    ${n}    ${spoof}[sent]    ${n} counted of ${spoof}[sent] sent
    Both Clones Reach The Core

A Home Over Its Rate Costs Its Neighbours Nothing
    [Documentation]    One home of the circuit sends 8 Mbit/s of a rate of
    ...    2: about a quarter comes back, and no other home of any
    ...    circuit loses a packet meanwhile.
    ${before} =    Loss Of Every Home
    ${over} =    Line Ping    line40    ${clone-mac}    ${clone-a}    --count 5000 --pps 1000 --size 972
    ${share} =    Evaluate    ${over}[replies] / ${over}[sent]
    Log    ${over}[replies] of ${over}[sent] at four times the rate    console=yes
    Should Be True    0.15 < ${share} < 0.35    ${share} of the frames came back at four times the rate
    ${after} =    Loss Of Every Home
    Lists Should Be Equal    ${before}    ${after}    a home over its rate cost another packets

# --- IPv6 past its first router lifetime ---

Every Home Is Advertised To For As Long As It Is Online
    [Documentation]    AIV-4, AIV-5 (rfc4861 6.2.4, rfc6085): the sessions
    ...    are minutes old and the Router Lifetime is 18 s, so only RAs
    ...    sent since keep a home's default route. Each of the twenty
    ...    IPoE homes hears its own, at its own MAC and on its own
    ...    C-VLAN, no two further apart than the interval plus the
    ...    second of a pass, and never as a burst: the twenty do not
    ...    share an instant. The circuits with exact tags or none
    ...    multicast theirs as before.
    [Tags]    slow
    ${out} =    Docker Exec Should Succeed    ${subscribers}    python3 /lib/line-probe.py ras --iface eth1 --seconds 40
    ${lines} =    Evaluate    json.loads($out)    modules=json
    FOR    ${cvlan}    IN RANGE    10    30
        Dictionary Should Contain Key    ${lines}    200.${cvlan}    no RA on C-VLAN ${cvlan} in 40 s
        ${ras} =    Get From Dictionary    ${lines}    200.${cvlan}
        ${gap} =    Evaluate    max(b['time'] - a['time'] for a, b in zip($ras, $ras[1:]))
        Should Be True    ${gap} <= 7.2    C-VLAN ${cvlan} went ${gap} s without an RA
        ${to} =    Evaluate    sorted({(r['dst_mac'], r['dst'], r['router_lifetime'], r['src_mac']) for r in $ras})
        Length Should Be    ${to}    1    C-VLAN ${cvlan}: ${to}
        Should Not Be Equal    ${to}[0][0]    33:33:00:00:00:01    C-VLAN ${cvlan} was sent a multicast frame
        Should Be Equal    ${to}[0][1]    ff02::1
        Should Be Equal As Integers    ${to}[0][2]    18
        Should Be Equal    ${to}[0][3]    ${virtual-mac}
    END
    FOR    ${line}    IN    200.99    400    ${EMPTY}
        ${ras} =    Get From Dictionary    ${lines}    ${line}
        # Beside it the answer to a home that solicits is unicast, as it
        # was (rfc4861 6.2.6).
        ${multicast} =    Evaluate    sum(1 for r in $ras if r['dst_mac'] == '33:33:00:00:00:01')
        Should Be True    ${multicast} >= 5    ${multicast} multicast RAs on circuit "${line}" in 40 s
    END
    ${busiest} =    Evaluate    max(collections.Counter(int(r['time'] * 10) for k, v in $lines.items() if k.startswith('200.') and k != '200.99' for r in v).values())    modules=collections
    # An interval under 9 s has no random part (rfc4861 6.2.1), so the
    # homes keep the spacing of their logins: twenty a second and every
    # other one IPoE, so about ten share each second's pass, one more or
    # less by where the passes fall. A burst is all twenty.
    Should Be True    ${busiest} <= 15    ${busiest} of the RAs left in one tenth of a second

# --- Resilience ---

A Switchover Carries Every Home To up2
    [Documentation]    AIV-11 (ADR 0129 point 6, TR-459 4.5.47.2): the
    ...    group moves with every line on it. Each C-VLAN is announced,
    ...    no session flaps, no flow is out for more than a second, and
    ...    the two homes with one MAC are two homes there as well.
    The Clones Log In
    Move The Group And Lose Less Than A Second    up-lab-2    up-lab-1    active-up2.json    ${lo-up2}
    Announced On Every Line    ${up2}
    Both Clones Reach The Core

A Switchover Back Carries Every Home To up1
    [Documentation]    AIV-11 in the other direction (rule 10).
    The Clones Log In
    Move The Group And Lose Less Than A Second    up-lab-1    up-lab-2    active-up1.json    ${lo-up1}
    Both Clones Reach The Core

A Killed VPP Puts Every Home Back On Its Line
    [Documentation]    The agent programs each session with its C-VLAN
    ...    from its own mirror, so every flow of every home moves again
    ...    and no session was renegotiated.
    The Clones Log In
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    ${both} =    Evaluate    ${ipoe-homes} + 2
    Wait For Sessions In VPP    ${up1}    ${both}
    Wait For PPPoE Sessions In VPP    ${up1}    ${ppp-homes}
    Wait Until Keyword Succeeds    60s    1s
    ...    Every Session Flow Moves    ${subscribers}    ${homes}
    Verify No Session Flaps    ${subscribers}
    Both Clones Reach The Core

An Agent That Restarts Finds Every Home As It Left It
    [Documentation]    Rule 12: the new agent adopts what VPP holds, the
    ...    sessions with their lines and each line's RA, and the audit is
    ...    clean. The active member first: back within the declaration
    ...    time it keeps the group and past it the group moves (ADR 0046
    ...    point 2), and either way no flow is out for a second. Then the
    ...    member that is backup, where nothing moves and nothing is
    ...    lost.
    ${before} =    Loss Of Every Home
    Restart The Agent    ${up1}
    ${after} =    Loss Of Every Home
    ${worst} =    Evaluate    max(b - a for x, y in zip($before, $after) for a, b in zip(x, y))
    Log    the worst flow lost ${worst} packets at 10 a second    console=yes
    Should Be True    ${worst} <= 10    a flow was out for more than a second (${worst} packets)
    ${active} =    Group Active Member    ${cp}
    ${backup} =    Set Variable If    '${active}' == 'up-lab-1'    ${up2}    ${up1}
    ${before} =    Loss Of Every Home
    Restart The Agent    ${backup}
    ${after} =    Loss Of Every Home
    Lists Should Be Equal    ${before}    ${after}    the backup's agent cost packets
    Verify No Session Flaps    ${subscribers}

A Control Plane That Restarts Knows Every Home By Its Line
    [Documentation]    AIV-9's other half: the sessions come back from
    ...    the records under the names they have, none is withdrawn, and
    ...    the renewals (T1 is 15 s) and PPP keepalives of the next half
    ...    minute find them.
    [Tags]    slow
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Restart CP    ${cp}
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    Sleep    30s    two renewals of every IPoE home
    Verify No Session Flaps    ${subscribers}
    Sessions Established Should Be    ${subscribers}    ${homes}
    ${restored} =    Last Log Line    ${cp}    "msg":"sessions restored"
    Should Contain    ${restored}    "withdrawn":0    ${restored}
    Every Session Flow Moves    ${subscribers}    ${homes}

A PPPoE Home Cleared By The Operator Hears It On Its C-VLAN
    [Documentation]    AIV-2: the Terminate-Request is the control
    ...    plane's own, with no frame of the home behind it and after a
    ...    restart that left it the record alone. The home answers and
    ...    ends, and no other does.
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${id} =    Evaluate    [i for i in $ids if i.startswith('sess-olt-ppp@17-')][0]
    Invoke Action    ${cp}    /subscriber-management/subscribers/subscriber[id=${id}]/clear    {"message": "lab clear"}
    ${left} =    Evaluate    ${homes} - 1
    Wait Until Keyword Succeeds    10s    0.5s    Sessions Established Should Be    ${subscribers}    ${left}
    Wait For PPPoE Sessions In VPP    ${up1}    ${${ppp-homes} - 1}

Every Home That Leaves Is Gone From Both User Planes
    [Documentation]    The releases, the PADTs and the scripted homes'
    ...    own: nothing is left on either member.
    ${gw} =    Set Variable    10.1.1.1
    The Clones Log In
    DHCP Client    ${subscribers}    line40    ${clone-mac}    release --server ${gw} --ciaddr ${clone-a} --unicast ${virtual-mac},${gw}
    DHCP Client    ${subscribers}    line41    ${clone-mac}    release --server ${gw} --ciaddr ${clone-b} --unicast ${virtual-mac},${gw}
    Stop BNG Blaster    ${subscribers}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait For Sessions Gone From VPP    ${up}
        Wait For PPPoE Sessions Gone From VPP    ${up}
        ${links} =    Execute VPP Command    ${up}    show bng srg ra
        Should Not Contain    ${links}    ether    an RA link outlived its session
    END
    No Subscribers Over gNMI    ${cp}

*** Keywords ***
Deploy The Access Network
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy The Access Network
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    81-any-inner-vlan    ${cover-nodes}

Line Ping
    [Documentation]    Echoes to the core from a host at the address with
    ...    the MAC on one line's device; what was sent and what came back
    ...    there.
    [Arguments]    ${line}    ${mac}    ${address}    ${extra}=--count 20 --pps 20
    ${out} =    Docker Exec Should Succeed    ${subscribers}
    ...    python3 /lib/line-probe.py ping --iface ${line} --mac ${mac} --gateway-mac ${virtual-mac} --src ${address} --dst ${far-end} ${extra}
    ${result} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${result}

The Clones Log In
    [Documentation]    The scripted client renews nothing and the lease is
    ...    a minute, so a case that needs the two logs them in again: a
    ...    client that comes back is given the address it holds.
    ${a} =    Client Exchange    ${subscribers}    line40    ${clone-mac}
    ${b} =    Client Exchange    ${subscribers}    line41    ${clone-mac}
    Set Suite Variable    ${clone-a}    ${a}[yiaddr]
    Set Suite Variable    ${clone-b}    ${b}[yiaddr]

Both Clones Reach The Core
    FOR    ${line}    ${address}    IN    line40    ${clone-a}    line41    ${clone-b}
        ${r} =    Line Ping    ${line}    ${clone-mac}    ${address}
        Should Be Equal As Integers    ${r}[replies]    ${r}[sent]    ${line} at ${address}: ${r}
    END

Restart The Agent
    [Arguments]    ${up}
    ${adoptions} =    Count Log Lines    ${up}    "msg":"dataplane adopted"
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Kill Agent    ${up}
    Wait For New Log Line    ${up}    "msg":"dataplane adopted"    ${adoptions}    30s
    Wait For New Audit Clean    ${cp}    ${audits}    60s

Loss Of Every Home
    [Documentation]    Every home's sequence gaps, each family both ways.
    ${loss} =    Create List
    FOR    ${id}    IN RANGE    1    ${homes} + 1
        ${t} =    Session Traffic    ${subscribers}    ${id}
        ${gaps} =    Evaluate    [v for k, v in sorted($t.items()) if k.endswith('-loss')]
        Append To List    ${loss}    ${gaps}
    END
    RETURN    ${loss}

Every Home Is Counted
    ${entries} =    Subscribers Over gNMI    ${cp}
    ${silent} =    Evaluate    [e['id'] for e in $entries if not int(e['state'].get('counters', {}).get('in-packets', 0)) or not int(e['state'].get('counters', {}).get('out-packets', 0))]
    Should Be Empty    ${silent}    homes with no packets counted

Move The Group And Lose Less Than A Second
    [Arguments]    ${to}    ${from}    ${config}    ${loopback}
    ${before} =    Loss Of Every Home
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/${config}
    Wait For SRG State    ${cp}    ${to}    ACTIVE
    Wait For SRG State    ${cp}    ${from}    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${loopback}
    Every Session Flow Moves    ${subscribers}    ${homes}
    ${after} =    Loss Of Every Home
    ${worst} =    Evaluate    max(b - a for x, y in zip($before, $after) for a, b in zip(x, y))
    Log    the worst flow lost ${worst} packets at 10 a second    console=yes
    Should Be True    ${worst} <= 10    a flow was out for more than a second (${worst} packets)
    Verify No Session Flaps    ${subscribers}

Announced On Every Line
    [Documentation]    The announce entries are the group's three gateway
    ...    addresses on each encapsulation its IPoE sessions use (ADR
    ...    0037, ADR 0041 point 6): the twenty homes' and the clones'
    ...    C-VLANs and the three other circuits. A PPPoE home is reached
    ...    by an LCP echo in its session instead (ADR 0035), which that
    ...    line of the log says.
    [Arguments]    ${up}
    ${lines} =    Evaluate    (${ipoe-homes} + 2) * 3
    Wait For Log Line    ${up}    "msg":"srg announced"    10s    "entries":${lines},"pppoe":true
