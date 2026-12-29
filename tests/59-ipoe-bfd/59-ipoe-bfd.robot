# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Liveness for an IPoE subscriber by BFD (osvbng #649, ADR 0109;
research/ipoe-subscriber-bfd.md, Exit): a single-hop BFD session
(rfc5880, rfc5881) between the subscriber's gateway and the address its
DHCP lease named as its router, osvbng the Passive end, the whole
session run by the user plane.

The lab is tests/03's two members of one resilience group with its
configuration, and one subscriber that is a real gateway: an FRR
container with a QinQ interface on the access bridge, udhcpc holding
its lease and FRR's bfdd speaking BFD, an implementation that shares
nothing with the plugin's. lib/bfd-tool.py reads the frames a daemon
does not show (the Ethernet source, the TTL, the UDP source port) and
sends the probe a gateway sends itself.

The service profile `basic` has BFD turned on by the suite's first
commit; a case that changes the profile puts it back, and renews the
gateway's lease with each change, since a profile change reaches an
installed session at its next renewal. Packet-level
reception checks (rfc5880 6.8.6, one case per discard) are the plugin's
own (osvbng-vpp perf/ipoe-bfd-check.sh); this suite proves the feature
from the gateway and from the control plane.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot

Suite Setup         Deploy BFD Lab
Suite Teardown      Destroy BFD Lab

*** Variables ***
${lab-name}         osvbng-ipoe-bfd
${lab-file}         ${CURDIR}/59-ipoe-bfd.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${gateway}          clab-${lab-name}-gateway
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${base}             ${CURDIR}/../03-srg-switchover/config/cp
# The gateway's access interface: outer 100, inner 7, the circuit
# ac-qinq, with a MAC the session's id is derived from.
${iface}            eth1.100.7
${mac}              02:00:00:00:59:01
${subscriber}       sess-ac-qinq-020000005901
${router}           10.1.1.1
${vmac}             02:00:5e:00:01:01
${bfd}              /subscriber-management/subscribers/subscriber[id=${subscriber}]/state/bfd
${tool}             python3 /lib/bfd-tool.py

*** Test Cases ***
Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits With BFD In The Service Profile
    [Documentation]    tests/03's configuration, then the service
    ...    profile's bfd container with only `enabled`: the timers and
    ...    the action are the schema's defaults (1000 ms, 1000 ms, 3,
    ...    REPORT; ADR 0109 point 5).
    Configure CP Should Succeed    ${cp}    ${base}/config.json
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/bfd-on.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

The Gateway Takes A Lease And Its Session Holds A BFD Session That Is Down
    [Documentation]    The lease names 10.1.1.1 as the router, the
    ...    group's gateway address. The session is installed with a BFD
    ...    session of its own (BFD-66: made by the install, never by a
    ...    packet), Down, with a discriminator the control plane drew
    ...    (BFD-6: nonzero).
    Gateway Has A Lease
    ${lease} =    Lease
    Should Be Equal    ${lease}[router]    ${router}
    Wait Until Keyword Succeeds    30s    1s    BFD Leaf Should Be    state    DOWN
    ${discriminator} =    BFD Leaf    local-discriminator
    Should Be True    ${discriminator} > 0

Nothing Is Sent Before The Gateway Speaks
    [Documentation]    BFD-1 (rfc5880 6.1, 6.8.7): the Passive end sends
    ...    no packet for a session whose remote discriminator it has not
    ...    learned. Three seconds of the gateway's link carry none.
    ${frames} =    Capture    3
    Should Be Empty    ${frames}    osvbng spoke first: ${frames}

The Session Comes Up With The Negotiated Intervals
    [Documentation]    bfdd, Active, at 1000 ms both ways and a
    ...    multiplier of 3: both ends Up; each end's transmit interval
    ...    is the greater of its own Desired Min TX and the other's
    ...    Required Min RX, 1 s, and the detection time 3 s (rfc5880
    ...    6.8.2, 6.8.4). The control plane shows what the forwarding
    ...    member reports: both states, both discriminators as the
    ...    gateway holds them the other way round, the interval and the
    ...    detection time.
    Gateway Speaks BFD
    Wait Until Keyword Succeeds    15s    1s    Gateway Peer Should Be    up
    Wait Until Keyword Succeeds    15s    1s    BFD Leaf Should Be    state    UP
    ${peer} =    Gateway Peer
    Should Be Equal As Integers    ${peer}[remote-receive-interval]    1000
    Should Be Equal As Integers    ${peer}[remote-transmit-interval]    1000
    Should Be Equal As Integers    ${peer}[remote-detect-multiplier]    3
    BFD Leaf Should Be    remote-state    UP
    BFD Leaf Should Be    local-discriminator    ${peer}[remote-id]
    BFD Leaf Should Be    remote-discriminator    ${peer}[id]
    BFD Leaf Should Be    transmit-interval    1000000
    BFD Leaf Should Be    detection-time    3000000
    BFD Leaf Should Be    detect-multiplier    3
    BFD Leaf Should Be    remote-detect-multiplier    3

The Answer Comes From The Gateway Address And The Virtual MAC With TTL 255 And One Source Port
    [Documentation]    rfc5881 sections 4 and 5 and ADR 0109 point 4 on
    ...    the wire: every packet from osvbng is sourced from the
    ...    lease's router address and the group's virtual MAC, with TTL
    ...    255, to UDP 3784 from one source port, 49152 plus the
    ...    discriminator modulo 16384, so every member sends the same.
    ...    No authentication, no Demand, no echo asked for, the C bit
    ...    set (the session runs through a control plane outage), about
    ...    one packet a second with the jitter of rfc5880 6.8.7.
    ${frames} =    Capture    6
    ${n} =    Get Length    ${frames}
    Should Be True    4 <= ${n} <= 9    ${n} packets in 6 s at 1 s: ${frames}
    ${discriminator} =    BFD Leaf    local-discriminator
    ${port} =    Evaluate    49152 + ${discriminator} % 16384
    FOR    ${f}    IN    @{frames}
        Should Be Equal    ${f}[src]    ${router}
        Should Be Equal    ${f}[src_mac]    ${vmac}
        Should Be Equal As Integers    ${f}[ttl]    255
        Should Be Equal As Integers    ${f}[sport]    ${port}
        Should Be Equal    ${f}[state]    Up
        Should Be Equal As Integers    ${f}[version]    1
        Should Be Equal As Integers    ${f}[my]    ${discriminator}
        Should Be Equal As Integers    ${f}[echo_rx]    0
        Should Be True    ${f}[cpi] and not ${f}[auth] and not ${f}[demand]    ${f}
    END

A Probe To The Gateway's Own Address Is Reflected With TTL 254 And Draws No Redirect
    [Documentation]    BFD-59, BFD-60, BFD-77: a packet the gateway
    ...    sends to its own address on UDP 3785 by way of the BNG
    ...    (rfc9747 section 2; draft-patterson-intarea-ipoe-health 3.4)
    ...    comes back forwarded, its TTL one less, with BFD running on
    ...    the same session, and no ICMP redirect is sent for it. The
    ...    member counts each one for the session.
    ${lease} =    Lease
    ${before} =    Probes Reflected    ${up1}
    ${out} =    Docker Exec Should Succeed    ${gateway}    ${tool} probe --iface ${iface} --gw-mac ${vmac} --addr ${lease}[address] --count 5
    ${r} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal As Integers    ${r}[returned]    5    ${r}
    Should Be Equal    ${r}[ttls]    ${{ [254] }}    ${r}
    Should Be Equal As Integers    ${r}[redirects]    0    ${r}
    ${after} =    Probes Reflected    ${up1}
    Should Be Equal As Integers    ${{ $after - $before }}    5    the member counted ${{ $after - $before }} of 5 reflected probes
    Gateway Peer Should Be    up

A Timer Change Is A Poll Sequence And The Session Stays Up
    [Documentation]    The profile's intervals move to 2000 ms on the
    ...    installed session: the entity is re-asserted in place, the
    ...    member runs a Poll Sequence (rfc5880 6.8.3) and the gateway
    ...    sees the new intervals with the session never leaving Up.
    ${downs} =    Gateway Session Downs
    Profile Becomes    slower
    Wait Until Keyword Succeeds    20s    1s    Gateway Peer Field Should Be    remote-receive-interval    2000
    Gateway Peer Field Should Be    remote-transmit-interval    2000
    Gateway Peer Should Be    up
    Profile Becomes    bfd-on
    Wait Until Keyword Succeeds    20s    1s    Gateway Peer Field Should Be    remote-receive-interval    1000
    Gateway Session Downs Should Be    ${downs}

A Switchover Is No Down At The Gateway
    [Documentation]    BFD-73, BFD-74 (ADR 0109 point 4; rule 10): the
    ...    group moves to up-lab-2 by the operator's commit and back.
    ...    The backup held the session with the same discriminator and
    ...    ran nothing; the member that becomes active resumes it from
    ...    the gateway's next packet. The gateway's session never
    ...    leaves Up, in either direction, and the control plane shows
    ...    it Up as the new forwarding member reports it.
    ${downs} =    Gateway Session Downs
    ${discriminator} =    BFD Leaf    local-discriminator
    FOR    ${overlay}    ${member}    IN    active-up2    up-lab-2    active-up1    up-lab-1
        Configure CP Should Succeed    ${cp}    ${base}/${overlay}.json
        Wait For State Leaf    ${cp}    /access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=${member}]/state/operational-state    ACTIVE    30s
        Wait Until Keyword Succeeds    20s    1s    BFD Leaf Should Be    state    UP
        # A detection time on from the move: still Up at the gateway.
        Sleep    4s    a detection time on from the move, as the comment above has it
        Gateway Peer Should Be    up
        Gateway Session Downs Should Be    ${downs}
        ${peer} =    Gateway Peer
        Should Be Equal As Integers    ${peer}[remote-id]    ${discriminator}    the gateway's session names another discriminator after the move to ${member}
        ${frames} =    Capture    3
        Should Not Be Empty    ${frames}    ${member} sends nothing after the switchover
    END

A Cleared Session Sends AdminDown And Comes Back Up After The Renew
    [Documentation]    BFD-45, BFD-46, BFD-69 (ADR 0109 point 6): the
    ...    operator clears the subscriber. The member sends AdminDown
    ...    with Diag 7 at least three times about a second apart
    ...    (rfc5880 6.8.16), from the gateway address and the virtual
    ...    MAC, after the session is gone. The gateway asks for its
    ...    lease again, the session is admitted again and its BFD
    ...    session comes Up again from Down.
    ${capture} =    Start Process    docker    exec    ${gateway}    python3    /lib/bfd-tool.py    capture    --iface    ${iface}    --seconds    6
    Sleep    1s    the capture's socket is open before the clear
    ${out} =    CLI Action    ${cp}    clear    subscriber    ${subscriber}
    ${result} =    Wait For Process    ${capture}    timeout=30s
    ${frames} =    Evaluate    [f for f in json.loads($result.stdout) if f['state'] == 'AdminDown']    modules=json
    ${n} =    Get Length    ${frames}
    Should Be True    ${n} >= 3    ${n} AdminDown packets after the clear: ${result.stdout}
    FOR    ${f}    IN    @{frames}
        Should Be Equal As Integers    ${f}[diag]    7
        Should Be Equal    ${f}[src]    ${router}
        Should Be Equal    ${f}[src_mac]    ${vmac}
        Should Be Equal As Integers    ${f}[ttl]    255
    END
    ${apart} =    Evaluate    $frames[2]['time'] - $frames[0]['time']
    Should Be True    1.5 <= ${apart} <= 2.5    three AdminDown packets over ${apart} s
    Wait Until Keyword Succeeds    10s    1s    Gateway Peer Should Be    down
    # What a gateway does on AdminDown: its lease, again.
    Gateway Renews
    Wait Until Keyword Succeeds    30s    1s    Gateway Peer Should Be    up
    Wait Until Keyword Succeeds    30s    1s    BFD Leaf Should Be    state    UP

A Blackhole Takes Both Ends Down After The Detection Time And Recovery Brings Them Up
    [Documentation]    BFD-7, BFD-30, BFD-70 under REPORT, the default:
    ...    with the gateway's link dropping everything both ways, each
    ...    end's detection time of 3 s expires. osvbng goes Down with
    ...    Diag 1 and goes quiet (rfc5880 6.8.7: no packet with a zero
    ...    remote discriminator); the subscriber's session stays. With
    ...    the link back the gateway's Down starts the handshake again
    ...    and both ends are Up.
    [Tags]    slow
    [Teardown]    Blackhole The Gateway    off
    Blackhole The Gateway    on
    Wait Until Keyword Succeeds    8s    1s    Gateway Peer Should Be    down
    Wait Until Keyword Succeeds    8s    1s    BFD Leaf Should Be    state    DOWN
    BFD Leaf Should Be    local-diagnostic    CONTROL_DETECTION_TIME_EXPIRED
    ${status} =    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${subscriber}]/state/status
    Should Be Equal    ${status.strip()}    ESTABLISHED    report-only ended the session
    Blackhole The Gateway    off
    Wait Until Keyword Succeeds    15s    1s    Gateway Peer Should Be    up
    Wait Until Keyword Succeeds    15s    1s    BFD Leaf Should Be    state    UP

Clear-Binding Ends The Session When BFD Leaves Up
    [Documentation]    BFD-57, BFD-58, BFD-70 (ADR 0109 point 7): with
    ...    the profile's down-action CLEAR_BINDING the same blackhole
    ...    ends the subscriber's session when its BFD session leaves Up
    ...    by its detection time, counted as a clear-binding. With the
    ...    link back the gateway takes its lease again and BFD is Up.
    [Tags]    slow
    [Teardown]    Run Keywords    Blackhole The Gateway    off    AND    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/report.json
    Profile Becomes    clear-binding
    Wait Until Keyword Succeeds    15s    1s    BFD Leaf Should Be    state    UP
    Blackhole The Gateway    on
    Wait Until Keyword Succeeds    10s    1s    Subscriber Should Be Gone
    ${cleared} =    Run CLI    ${cp}    show    /subscriber-management/statistics/state/counters/bfd-clear-bindings
    Should Be True    ${cleared.strip()} >= 1
    Blackhole The Gateway    off
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/report.json
    Gateway Renews
    Wait Until Keyword Succeeds    30s    1s    Gateway Peer Should Be    up
    Wait Until Keyword Succeeds    30s    1s    BFD Leaf Should Be    state    UP

A Profile Without BFD Answers None And Still Reflects The Probe
    [Documentation]    BFD-66, BFD-77 (ADR 0109 points 3 and 5): BFD
    ...    turned off in the profile is one re-assert of the session
    ...    without its BFD member. The subscriber shows no bfd state,
    ...    the member sends no BFD to the gateway, whose session goes
    ...    Down by its own detection time, and the probe to the
    ...    gateway's own address is still reflected. Turned on again,
    ...    the session comes Up.
    Profile Becomes    bfd-off
    Wait Until Keyword Succeeds    15s    1s    Subscriber Should Show No BFD
    Wait Until Keyword Succeeds    10s    1s    Gateway Peer Should Be    down
    ${frames} =    Capture    3
    Should Be Empty    ${frames}    BFD from a session without it: ${frames}
    ${lease} =    Lease
    ${out} =    Docker Exec Should Succeed    ${gateway}    ${tool} probe --iface ${iface} --gw-mac ${vmac} --addr ${lease}[address] --count 3
    ${r} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal As Integers    ${r}[returned]    3    ${r}
    Profile Becomes    bfd-on
    Wait Until Keyword Succeeds    30s    1s    Gateway Peer Should Be    up
    Wait Until Keyword Succeeds    30s    1s    BFD Leaf Should Be    state    UP

The Session Runs On While The Control Plane Is Away
    [Documentation]    BFD-75 (ADR 0086; ADR 0109 point 2): the session
    ...    is the user plane's. With the control plane stopped for four
    ...    detection times the member goes on answering: the gateway's
    ...    session never leaves Up, the packets keep coming about a
    ...    second apart with the session's discriminator, and the member
    ...    holds the session Up with no Down counted. The stop is far
    ...    inside the fault window, the product's 15 minutes here,
    ...    after which a user plane gives up its sessions by design
    ...    (TR-459 R-173).
    ...    The control plane returns to the same session, and its
    ...    return is no Down either.
    [Teardown]    Start CP    ${cp}
    Wait Until Keyword Succeeds    30s    1s    Gateway Peer Should Be    up
    # The gateway renews thirty seconds after its last ACK and gives
    # its address up ten seconds into a renewal nobody answers (udhcpc,
    # -t 10 -T 2), which takes its BFD session Down by itself. Its
    # renewal is put behind the stop, where no control plane answers
    # (#997).
    Gateway Renews
    ${downs} =    Gateway Session Downs
    ${discriminator} =    BFD Leaf    local-discriminator
    ${member-downs} =    Member BFD Downs    ${up1}
    Stop CP    ${cp}
    Sleep    9s    three detection times with no control plane
    ${frames} =    Capture    3
    ${n} =    Get Length    ${frames}
    Should Be True    2 <= ${n} <= 5    ${n} packets in 3 s with the control plane away: ${frames}
    FOR    ${f}    IN    @{frames}
        Should Be Equal    ${f}[state]    Up
        Should Be Equal As Integers    ${f}[my]    ${discriminator}
    END
    Gateway Peer Should Be    up
    Gateway Session Downs Should Be    ${downs}
    ${shown} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    Should Contain    ${shown}    bfd Up diag 0, remote Up    the member's session while the control plane is away
    ${now} =    Member BFD Downs    ${up1}
    Should Be Equal As Integers    ${now}    ${member-downs}    the member counted a Down with the control plane away
    Start CP    ${cp}
    # The restored control plane holds the session with its BFD
    # container; the member reports into it at the next change
    # (docs/config/subscriber-bfd.md), and none happens here.
    Wait Until Keyword Succeeds    60s    1s    Subscriber Should Be Established With BFD
    Gateway Peer Should Be    up
    Gateway Session Downs Should Be    ${downs}
    ${now} =    Member BFD Downs    ${up1}
    Should Be Equal As Integers    ${now}    ${member-downs}    the member counted a Down across the control plane's return

A Dataplane Restart Is A Down With Diag 4 And A Recovery
    [Documentation]    BFD-47 (rfc5880 6.8.15; ADR 0109 point 17): the
    ...    active member's VPP is killed and its new life is
    ...    reprogrammed from the agent's mirror. The forwarding state
    ...    the gateway relied on was lost, so the session that is put
    ...    back is Down with Diag 4, Forwarding Plane Reset: the packets
    ...    that answer the gateway until the session is Up again carry
    ...    it, none of them says Up with it, and once both ends are Up
    ...    the diagnostic is gone. The control plane is stopped for the
    ...    restart, far inside the fault window, so the member
    ...    stays active: with it running, the group is promoted to the
    ...    other member while this one's routing converges, and the
    ...    gateway is answered by a member that was never reset, with
    ...    no diagnostic, which is as right.
    [Tags]    slow
    [Teardown]    Start CP    ${cp}
    Configure CP Should Succeed    ${cp}    ${base}/active-up1.json
    Wait For State Leaf    ${cp}    /access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up-lab-1]/state/operational-state    ACTIVE    60s
    Wait Until Keyword Succeeds    30s    1s    Gateway Peer Should Be    up
    Wait Until Keyword Succeeds    30s    1s    Member BFD Should Be    ${up1}    bfd Up diag 0, remote Up
    # The gateway's renewal is put behind the stop, as in the case
    # above (#997): a lease lost with the control plane away is a
    # second Down, with Diag 1, inside the capture.
    Gateway Renews
    ${shown} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    ${m} =    Should Match Regexp    ${shown}    discriminator (\\d+) remote
    ${discriminator} =    Set Variable    ${m}[1]
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${capture} =    Start Process    docker    exec    ${gateway}    python3    /lib/bfd-tool.py    capture    --iface    ${iface}    --seconds    20
    Sleep    1s    the capture's socket is open before the kill
    Stop CP    ${cp}
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    15s
    Wait Until Keyword Succeeds    15s    1s    Gateway Peer Should Be    up
    Start CP    ${cp}
    ${result} =    Wait For Process    ${capture}    timeout=60s
    ${frames} =    Evaluate    json.loads($result.stdout)    modules=json
    ${reset} =    Evaluate    [f for f in $frames if f['diag'] == 4]
    Should Not Be Empty    ${reset}    no packet with Diag 4 after the dataplane restart: ${result.stdout}
    FOR    ${f}    IN    @{reset}
        Should Be True    $f['state'] in ('Down', 'Init')    Diag 4 on a packet in state ${f}[state]
        Should Be Equal As Integers    ${f}[my]    ${discriminator}
        Should Be Equal    ${f}[src_mac]    ${vmac}
    END
    ${after} =    Evaluate    [f for f in $frames if f['time'] > $reset[-1]['time']]
    Should Not Be Empty    ${after}    nothing sent after the last packet with Diag 4
    FOR    ${f}    IN    @{after}
        Should Be Equal    ${f}[state]    Up
        Should Be Equal As Integers    ${f}[diag]    0
    END
    Member BFD Should Be    ${up1}    bfd Up diag 0, remote Up
    Wait Until Keyword Succeeds    60s    1s    Subscriber Should Be Established With BFD
    Gateway Peer Should Be    up

*** Keywords ***
Subscriber Should Be Established With BFD
    ${status} =    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${subscriber}]/state/status
    Should Be Equal    ${status.strip()}    ESTABLISHED
    ${rc}    ${reason} =    Run Keyword And Ignore Error    BFD Leaf    not-installed-reason
    Should Be Equal    ${rc}    FAIL    the session holds no BFD session: ${reason}

Member BFD Should Be
    [Arguments]    ${up}    ${expected}
    ${shown} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    Should Contain    ${shown}    ${expected}    the member's BFD session

Member BFD Downs
    [Documentation]    How often the member's one BFD session left Up, as
    ...    the plugin counts it (`show bng_ipoe sessions`).
    [Arguments]    ${up}
    ${shown} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${m} =    Should Match Regexp    ${shown}    dropped \\d+, down (\\d+)
    RETURN    ${{ int($m[1]) }}

Gateway Has A Lease
    [Documentation]    The gateway's QinQ interface with the suite's
    ...    MAC, and udhcpc holding a lease on it for as long as the lab
    ...    stands; a standing lab's lease is kept.
    ${rc}    ${out} =    Docker Exec    ${gateway}    test -s /tmp/lease && kill -0 $(cat /tmp/udhcpc.pid)
    IF    ${rc} == 0    RETURN
    Docker Exec Should Succeed    ${gateway}
    ...    ip link show ${iface} >/dev/null 2>&1 || { ip link set eth1 address ${mac} && ip link set eth1 up && ip link add link eth1 name eth1.100 type vlan id 100 && ip link add link eth1.100 name ${iface} type vlan id 7 && ip link set eth1.100 up && ip link set ${iface} up; }
    Docker Exec Should Succeed    ${gateway}    udhcpc -i ${iface} -s /lib/udhcpc-lease.sh -p /tmp/udhcpc.pid -b -t 10 -T 2 >/tmp/udhcpc.log 2>&1
    Wait Until Keyword Succeeds    30s    1s    Docker Exec Should Succeed    ${gateway}    test -s /tmp/lease

Lease
    [Documentation]    The lease as udhcpc's script last wrote it.
    ${out} =    Docker Exec Should Succeed    ${gateway}    cat /tmp/lease
    ${f} =    Split String    ${out.strip()}
    ${lease} =    Create Dictionary    address=${f}[0]    router=${f}[1]    at=${f}[2]
    RETURN    ${lease}

Gateway Renews
    [Documentation]    The gateway asks for its lease again (udhcpc's
    ...    SIGUSR1), as a gateway told AdminDown does: a renewal the
    ...    server no longer knows is refused, and the client starts
    ...    over and is bound again.
    ${before} =    Run Keyword And Ignore Error    Lease
    Docker Exec Should Succeed    ${gateway}    kill -USR1 $(cat /tmp/udhcpc.pid)
    Wait Until Keyword Succeeds    30s    1s    Lease Should Be Newer Than    ${before}

Lease Should Be Newer Than
    [Arguments]    ${before}
    ${lease} =    Lease
    IF    '${before}[0]' == 'PASS'
        Should Be True    ${lease}[at] > ${before}[1][at] or '${lease}[address]' != '${before}[1][address]'    the lease is the one from before the renew
    END

Gateway Speaks BFD
    [Documentation]    bfdd's peer for the lease's router, from the
    ...    leased address on the access interface: Active, 1000 ms each
    ...    way, a multiplier of 3 (the gateway app's defaults).
    ${lease} =    Lease
    Docker Exec Should Succeed    ${gateway}
    ...    vtysh -c "configure terminal" -c "bfd" -c "peer ${router} interface ${iface} local-address ${lease}[address]" -c "receive-interval 1000" -c "transmit-interval 1000" -c "detect-multiplier 3" -c "no shutdown"

Gateway Peer
    [Documentation]    bfdd's view of its one peer.
    ${out} =    Docker Exec Should Succeed    ${gateway}    vtysh -c "show bfd peers json"
    ${peers} =    Evaluate    [p for p in json.loads($out[re.search(r'^\\[', $out, re.M).start():]) if p.get('peer') == $router]    modules=json,re
    Length Should Be    ${peers}    1    bfdd's peers: ${out}
    RETURN    ${peers}[0]

Gateway Peer Should Be
    [Arguments]    ${status}
    ${peer} =    Gateway Peer
    Should Be Equal    ${peer}[status]    ${status}    the gateway's session is ${peer}[status]: ${peer}

Gateway Peer Field Should Be
    [Arguments]    ${field}    ${value}
    ${peer} =    Gateway Peer
    Should Be Equal As Strings    ${peer}[${field}]    ${value}    ${field} at the gateway: ${peer}

Gateway Session Downs
    [Documentation]    How often bfdd's session left Up (its
    ...    session-down counter).
    ${out} =    Docker Exec Should Succeed    ${gateway}    vtysh -c "show bfd peers counters json"
    ${peers} =    Evaluate    [p for p in json.loads($out[re.search(r'^\\[', $out, re.M).start():]) if p.get('peer') == $router]    modules=json,re
    Length Should Be    ${peers}    1    bfdd's counters: ${out}
    RETURN    ${peers}[0][session-down]

Gateway Session Downs Should Be
    [Arguments]    ${expected}
    ${downs} =    Gateway Session Downs
    Should Be Equal As Integers    ${downs}    ${expected}    the gateway's session went Down ${{ $downs - $expected }} time(s)

Capture
    [Documentation]    The BFD Control packets osvbng sent the gateway
    ...    over the seconds, as lib/bfd-tool.py reads them off the link.
    [Arguments]    ${seconds}
    ${out} =    Docker Exec Should Succeed    ${gateway}    ${tool} capture --iface ${iface} --seconds ${seconds}
    ${frames} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${frames}

Blackhole The Gateway
    [Documentation]    Everything on the gateway's link dropped both
    ...    ways (a tc filter on eth1), or passed again.
    [Arguments]    ${state}
    IF    '${state}' == 'on'
        Docker Exec Should Succeed    ${gateway}
        ...    tc qdisc replace dev eth1 clsact && tc filter add dev eth1 ingress matchall action drop && tc filter add dev eth1 egress matchall action drop
    ELSE
        # Lifted whether or not it was on: a case's teardown calls this.
        Docker Exec    ${gateway}    tc qdisc del dev eth1 clsact
    END

Profile Becomes
    [Documentation]    One of the suite's overlays of the service profile
    ...    committed, and the gateway's lease renewed: a profile change
    ...    reaches an installed session when the session is next
    ...    asserted, which a renewal does (a CoA does it at once; ADR
    ...    0045 point 8).
    [Arguments]    ${overlay}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/${overlay}.json
    Gateway Renews

Probes Reflected
    [Documentation]    The member's count of the probes it reflected for
    ...    the one session (`show bng_ipoe sessions`).
    [Arguments]    ${up}
    ${shown} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${m} =    Should Match Regexp    ${shown}    probes reflected (\\d+)
    RETURN    ${{ int($m[1]) }}

BFD Leaf
    [Documentation]    One leaf of the subscriber's bfd state as the
    ...    control plane's CLI shows it.
    [Arguments]    ${leaf}
    ${out} =    Run CLI    ${cp}    show    ${bfd}/${leaf}
    RETURN    ${out.strip()}

BFD Leaf Should Be
    [Arguments]    ${leaf}    ${expected}
    ${value} =    BFD Leaf    ${leaf}
    Should Be Equal As Strings    ${value}    ${expected}    the subscriber's bfd ${leaf}

Subscriber Should Show No BFD
    ${rc}    ${out} =    Run Keyword And Ignore Error    BFD Leaf    state
    Should Be Equal    ${rc}    FAIL    the subscriber still shows bfd state ${out}
    ${status} =    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${subscriber}]/state/status
    Should Be Equal    ${status.strip()}    ESTABLISHED

Subscriber Should Be Gone
    ${rc}    ${out} =    Run Keyword And Ignore Error    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${subscriber}]/state/status
    Should Be Equal    ${rc}    FAIL    the subscriber is still on record: ${out}

Deploy BFD Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy BFD Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    59-ipoe-bfd    ${cover-nodes}
