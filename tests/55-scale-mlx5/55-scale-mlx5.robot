# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The scale characterisation of one box: how many subscribers it holds,
how fast they come up, and what each costs in memory. v0 was fixed for
DHCP and PPPoE storms on the rig, so this measures the new code on real
hardware before it claims a number: deploy/box's compose file on an
osvbng-dut node, access0 the ConnectX-5's port 0 through DPDK,
bngblaster on the access bridge beside the 10G port its far end is
patched back to by the peer node (tests/49-box-compose's shape), the
product's defaults for every timer.

IPoE (dual stack: DHCPv4, DHCPv6 IA_NA and IA_PD) and PPPoE (CHAP,
IPCP, IP6CP, DHCPv6 IA_PD) each ramp through ${waves} subscribers at
${rate} a second, and IPoE again with a CGNAT mapping a subscriber
(the pool cgn-scale, port block allocation, one block each), and
PPPoE again with every subscriber tunnelled to one of four L2TP LNSs
(the box as a LAC, bngblaster the LNSs behind the core), and IPoE
and PPPoE together inside a VXLAN tunnel (the subscribers container
the access leaf, its underlay a VLAN of the same port), and IPoE
relayed and then proxied in both families to a Kea server behind the
core, and PPPoE with its DHCPv6 relayed and then proxied to the same
server (ADR 0106). A wave
holds when every session establishes within its window, the dataplane
holds every one within the window again, none of its packets was
handed from one worker to another by cgnat-in2out, the control plane
shed no frame on its way to the user plane, and all are gone
from the dataplane within the stop window of the end of bngblaster's
stop; the
ramp stops at the first that does not, which is the ceiling it
records. Each wave records the time to full, the time until the
dataplane held them all, bngblaster's average setup rate, the time
from the stop to the last session gone, and the memory of the CP,
Redis, the UP's agent, VPP and FRR with the journal's bytes, before,
at full and after the release (what does not come back is a leak).
The figures land in scale-results.json beside the log and on the
console.

With -v aaa:radius every subscriber authenticates and is accounted
through FreeRADIUS (config/cp/radius.json over the base): the wave
holds only when the server logged one Start and one Stop per
subscriber, and each wave records the counts.

As it stands the suite is what a minor or a major release is held to
(osvbng #827), in the release cycle's load leg (hw.yml): one wave of
50,000 of each protocol, offered at 5,000 a second, which is what
docs/hardware/scale.md says the box holds. How fast it brought them up
is recorded and not judged. With other waves it finds a ceiling:
make lab suite=55-scale-mlx5 ROBOT_ARGS="-v
waves:5000_10000_20000_50000 -v rate:1000 -v outstanding:800" on a
nic-cx5 node, with -v aaa:radius for the RADIUS waves.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot
Resource            ../hw.robot
Suite Setup         Deploy Box
Suite Teardown      Destroy Box

*** Variables ***
${lab-name}         osvbng-scale-mlx5
${lab-file}         ${CURDIR}/55-scale-mlx5.clab.yml
${box}              ${CURDIR}/../../deploy/box
${compose}          docker compose --env-file ${CURDIR}/box.env -f ${box}/docker-compose.yml -f ${box}/nic-mlx5.yml -f ${CURDIR}/profile.yml
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-scl
${hw}               ${CURDIR}/../lib/hw-mlx5.sh
${sample}           ${CURDIR}/../lib/scale-memory.sh
${show-cost}        ${CURDIR}/../lib/show-cost.py
${logical-up}       up-box-1
${waves}            50000
${rate}             5000
# IPoE and PPPoE together: bngblaster shares the sessions between its
# two access interfaces, so 100000 is 50,000 of each held at once.
${mixed}            100000
# The two populations of the churn case, each this many subscribers.
${churn}            20000
# local: the base configuration's ACCEPT_ALL and LOCAL policies;
# radius: FreeRADIUS for both (config/cp/radius.json).
${aaa}              local
# bngblaster's sessions in setup at once (its own default, 800): the
# setup rate is at most this over one session's setup time, so a wave
# that should find the box's ceiling and not the tool's raises it.
${outstanding}      10000
${freeradius}       clab-${lab-name}-freeradius
# The soak: ${soak} subscribers, half IPoE and half PPPoE, under
# bngblaster's monkey testing for ${soak-minutes} minutes, sampled
# every ${soak-sample} seconds, each session carrying ${soak-traffic}
# packets a second each way in each family. 0 minutes skips the case:
# a soak is asked for by name, -v soak-minutes:120.
${soak}             20000
${soak-minutes}     0
${soak-sample}      300
${soak-traffic}     0

*** Test Cases ***
The CP And Redis Come Up From The Compose File
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s
    # The RADIUS server is on containerlab's management network; the
    # CP joins it at the address the server's clients.conf admits.
    ${rc}    ${out} =    Run And Return Rc And Output    docker network connect --ip 172.31.100.10 osvbng-clab ${cp} 2>&1
    Should Be True    ${rc} == 0 or 'already exists' in $out    the CP did not join the management network: ${out}

Configuration Commits Over gNMI Before The UP Exists
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    IF    '${aaa}' == 'radius'
        Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/radius.json
    END

The UP Comes Up, Attaches And Converges
    Compose Should Succeed    up -d up
    Wait For UP Attached    ${up}    90s
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}

The Agent Runs On The CPU The Dataplane Leaves Spare
    [Documentation]    ADR 0102: box.env gives the user plane CPUs 4 to
    ...    7 and the configuration asks for two workers, so VPP's main
    ...    thread is on 4, its workers on 5 and 6, and every thread of
    ...    the agent on 7 at the default priority. On the main thread's
    ...    CPU the dataplane held a wave seconds after the control plane
    ...    answered it, which is what the waves below measure as
    ...    seconds_to_installed beside seconds_to_full.
    Wait Until Keyword Succeeds    30s    2s    Agent Threads Should Run On    ${up}    7    0
    ${main} =    VPP Thread CPU    ${up}    vpp_main
    Should Be Equal As Strings    ${main}    4

IPoE Subscribers Ramp Until A Wave Does Not Hold
    [Tags]    slow
    Ramp    ipoe

PPPoE Subscribers Ramp Until A Wave Does Not Hold
    [Tags]    slow
    Ramp    pppoe

IPoE Subscribers With A NAT Mapping Ramp Until A Wave Does Not Hold
    [Documentation]    The IPoE ramp again on the circuit whose profile
    ...    names the pool cgn-scale, so every subscriber holds a mapping
    ...    and one block of ports: what CGNAT adds to a session's setup,
    ...    its release and its memory. A wave holds only when the pool
    ...    counted one mapping a subscriber at full and none after the
    ...    release. The waves carry no traffic, so no translation session
    ...    is ever made.
    [Tags]    slow
    Ramp    ipoe-nat

PPPoE Subscribers Tunnelled To An LNS Ramp Until A Wave Does Not Hold
    [Documentation]    The box as an L2TP LAC: the PPPoE ramp on the
    ...    circuit ac-pppoe-lac, whose every subscriber is placed as a
    ...    call in one of four tunnels (the tunnel set lns-scale) to
    ...    bngblaster's LNSs behind the core. What a tunnelled session
    ...    costs in setup, release and memory beside one terminated
    ...    here. The dataplane's count is the sessions its tunnels
    ...    carry (`show bng_l2tp tunnels`), never the session listing.
    [Tags]    slow
    Ramp    l2tp

PPP Subscribers Called In By Four LACs Ramp Until A Wave Does Not Hold
    [Documentation]    osvbng #663: the box as an LNS. bngblaster 1.0.0
    ...    is four LACs behind the core (its `pppol2tp` access and
    ...    `l2tp-client`), each with one tunnel to the tunnel group
    ...    tg-scale at srg-lns's local address, the calls spread over
    ...    them; every subscriber authenticates by CHAP and takes an
    ...    IPv4 address from the PPP pool. The calls arrive on the
    ...    uplink, so nothing of this wave crosses the access port.
    ...    The LACs start LCP when their ICCN is acknowledged
    ...    (`lcp-start` iccn-ack): started with the ICCN, the
    ...    subscriber's first Configure-Request arrives before any LNS
    ...    can hold the session, is dropped there (ADR 0087, the
    ...    alternative not taken), and each call then waits bngblaster's
    ...    own five second Restart timer, which is the tester's bound
    ...    and not the box's.
    ...    The suite's bngblaster is 1.3.0 for this wave: 0.9.30, the
    ...    other suites', has no LAC mode, and skipping the wave on it
    ...    let a release pass with no LNS measured (osvbng #827).
    ...    This wave keeps bngblaster's own 800 sessions in setup at
    ...    once, whatever ${outstanding} is. A call in setup is an ICCN
    ...    in its LAC's control channel queue, and bngblaster 1.3.0
    ...    does not send from that queue on a ZLB (bbl_l2tp.c: only a
    ...    message that is not a ZLB starts its transmit job, which
    ...    otherwise runs once a second). When the wave's last ICRQs
    ...    are answered nothing but ZLBs acknowledges it, so it sends
    ...    one window a second, about 21 ICCNs a second a tunnel where
    ...    it sent 93. With 10,000 in setup that is 2,500 ICCNs queued
    ...    a tunnel, two minutes of sending, and the box clears a call
    ...    whose ICCN has not come one retransmission cycle after its
    ...    ICRP was acknowledged (ADR 0087 point 13, 47 s at the
    ...    defaults): 3,745 and 4,144 of 50,000 were cleared that way
    ...    in two runs, each of the second run's 47.0 to 47.2 s after
    ...    the acknowledgement in a capture at the core.
    ...    With 800 the queue is 200 a tunnel, about ten seconds.
    ...    It is offered at 1,000 a second, as docs/hardware/scale.md
    ...    measured it, whatever ${rate} is: the control channels carry
    ...    about 350 calls a second between them (osvbng #964), so a
    ...    wave of 50,000 takes 150 to 165 s, and the window a wave is
    ...    given is sized from its offer, 180 s at 5,000 a second.
    [Tags]    slow
    Set Test Variable    ${outstanding}    800
    Set Test Variable    ${rate}    1000
    Ramp    lns

IPoE And PPPoE Subscribers Inside A VXLAN Tunnel Ramp Until A Wave Does Not Hold
    [Documentation]    The access network handed over as a VXLAN
    ...    service: every subscriber of the wave, half IPoE and half
    ...    PPPoE, is on a circuit inside the terminator vx-scale (VNI
    ...    10155, the VTEP the group's local address), whose underlay
    ...    is the uplink ci-leaf0 on VLAN 10 of the ConnectX-5's port.
    ...    The subscribers container is the leaf. What the tunnel adds
    ...    to a session's setup, release and memory beside the same
    ...    subscribers on the port.
    [Tags]    slow
    Ramp    vxlan

IPoE Subscribers Relayed To A DHCP Server Ramp Until A Wave Does Not Hold
    [Documentation]    The box as a DHCP relay in both families: the
    ...    IPoE ramp on the circuit ac-ipoe-relay, whose profile's mode
    ...    is RELAY, every DHCPv4 and DHCPv6 exchange forwarded through
    ...    the user plane to a Kea server behind the core and its
    ...    answer back to the subscriber. What a relayed session costs
    ...    in setup, release and memory beside one this box leases
    ...    itself.
    [Tags]    slow
    Ramp    relay

IPoE Subscribers Proxied To A DHCP Server Ramp Until A Wave Does Not Hold
    [Documentation]    The relay wave again on the circuit ac-ipoe-proxy,
    ...    whose profile's mode is PROXY: the box a server toward the
    ...    subscriber and a client of Kea, every lease the upstream's
    ...    with the client's own lifetimes (client-lease 300 s) and the
    ...    box's identifier on it. What the proxy's records and rewrites
    ...    add to a relayed session.
    [Tags]    slow
    Ramp    proxy

PPPoE Subscribers Whose DHCPv6 Is Relayed Ramp Until A Wave Does Not Hold
    [Documentation]    ADR 0106: the PPPoE ramp on the circuit
    ...    ac-pppoe-relay, whose profile's ipv6 mode is RELAY, so the
    ...    link, its IPv4 address and its SLAAC prefix are the box's and
    ...    the delegated prefix is Kea's, every DHCPv6 message of the
    ...    session forwarded from the circuit's gateway and its reply
    ...    found by its record and sent into the session. What the
    ...    relay adds to a PPPoE session's setup, release and memory.
    [Tags]    slow
    Ramp    pppoe-relay

PPPoE Subscribers Whose DHCPv6 Is Proxied Ramp Until A Wave Does Not Hold
    [Documentation]    The same on the circuit ac-pppoe-proxy, the ipv6
    ...    mode PROXY with a client lease of 300 s.
    [Tags]    slow
    Ramp    pppoe-proxy

IPoE And PPPoE Subscribers Held Together
    [Documentation]    One wave of ${mixed} dual-stack subscribers, half
    ...    IPoE and half PPPoE, up at once: the box as an ISP runs it,
    ...    both access protocols sharing the control plane, the punt
    ...    path and the dataplane.
    [Tags]    slow
    ${result} =    Wave    mixed    ${mixed}
    Record Result    ${result}
    Should Be True    ${result}[held]    ${mixed} IPoE and PPPoE subscribers together did not hold

Releases End Their Sessions While Starts Are Offered Above The Rate
    [Documentation]    ADR 0099 (OVL-10): two populations of ${churn}
    ...    IPoE subscribers on one circuit, each its own bngblaster
    ...    (a second instance tells its MACs apart with mac-modifier).
    ...    With the first established, it is stopped at half ${rate} a
    ...    second in the instant the second starts at ${rate}, so
    ...    DHCPRELEASEs within the DHCPv4 punt rate share it, and the
    ...    control plane's queues, with DHCPDISCOVERs above it. A
    ...    DHCPRELEASE is sent once: every one must end its session
    ...    while the starts wait their turn, so when the second
    ...    population is up the dataplane and the control plane hold
    ...    exactly it. One instance cannot do this: its session-stop for
    ...    a group releases the whole group in one burst, at no rate.
    ...    The DHCPv4 policer is set to ${rate} packets a second once the
    ...    first population is up, half of what the starts send, so the
    ...    starts are above the rate whatever the default is (20000
    ...    since ADR 0101, which a start rate of 5000 a second does not
    ...    reach). The first population comes up unpoliced: its setup is
    ...    the state the case needs, not what it measures.
    ...    The wait for the second population is sized from the rate the
    ...    policer leaves it, not from its start rate. Clients that were
    ...    policed retry together, every 5 s (churn.json), and of each
    ...    such burst the bucket passes ${rate}/5 frames, so setups
    ...    settle at two bursts a retry: 80 a second at the default
    ...    ${rate} of 1000, which is 250 s for 20000 subscribers. The
    ...    wait this case had was 240 s there, for both populations,
    ...    and runs at the defaults failed on nothing but that.
    [Tags]    slow
    ${burst} =    Evaluate    max(int(${rate} / 5), 1)
    ${half} =    Evaluate    int(${rate} / 2)
    Write Churn Config    leaving    0    true    ${half}
    Write Churn Config    arriving    1    false    ${rate}
    ${up-window} =    Evaluate    int(${churn} / ${rate} * 6) + 120
    ${window} =    Evaluate    int(${churn} / (2 * ${burst} / 5) * 1.5) + 120
    # The leaving population on its own socket and report, so the
    # shared keywords, which know one of each, drive the arriving one.
    Docker Exec    ${subscribers}    rm -f /tmp/leaving.json /tmp/leaving.sock
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${subscribers} bngblaster -C /waves/churn-leaving.json -J /tmp/leaving.json -L /tmp/leaving.log -S /tmp/leaving.sock -b -f
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait Until Keyword Succeeds    ${up-window}s    2s    Leaving Population Should Be Established
    Wait Until Keyword Succeeds    ${up-window}s    2s    IPoE Sessions In VPP Should Number    ${churn}
    Execute VPP Command    ${up}    bng_punt policer protocol dhcpv4 rate ${rate} burst ${burst}
    ${leaving} =    Docker Exec Should Succeed    ${subscribers}    pidof bngblaster
    Start BNG Blaster In Background    ${subscribers}    /waves/churn-arriving.json
    # bngblaster 1.3.0 opens its control socket before it has made its
    # interfaces and sessions, answers session-counters from then on
    # and refuses session-start with a 503 warning, which its CLI
    # exits 0 on, until its main loop runs. Given in that gap, a few
    # hundred milliseconds here, the start was refused unseen and the
    # arriving population stayed terminated: 0 of ${churn}.
    Wait Until Keyword Succeeds    30s    200ms    Arriving Population Should Take Commands
    # One shell, so the stop and the start are the same instant.
    ${started} =    Docker Exec Should Succeed    ${subscribers}
    ...    kill -INT ${leaving.strip()} && bngblaster-cli ${BLASTER_SOCKET} session-start session-group-id 1
    Should Contain    ${started}    "code": 200    the arriving population's session-start was refused: ${started}
    Wait Until Keyword Succeeds    ${window}s    1s
    ...    Docker Exec Should Succeed    ${subscribers}    test -f /tmp/leaving.json
    Wait For Sessions Established    ${subscribers}    ${churn}    timeout=${window}s
    # The second population is up and the first one's releases are all
    # sent. What the box holds now is the second, to the session.
    Wait Until Keyword Succeeds    ${window}s    2s    IPoE Sessions In VPP Should Number    ${churn}
    ${on_cp} =    Subscriber Session Count    ${cp}
    Should Be Equal As Integers    ${on_cp}    ${churn}    the control plane holds ${on_cp} sessions for ${churn} subscribers
    ${errors} =    Execute VPP Command    ${up}    show errors
    Should Not Contain    ${errors}    policed (ending): DHCPv4    releases were policed:\n${errors}
    Should Contain    ${errors}    policed (new): DHCPv4    no start was policed, so the releases had no starts to be served ahead of:\n${errors}
    Stop BNG Blaster    ${subscribers}    ${window}s
    Wait Until Keyword Succeeds    ${window}s    2s    No IPoE Sessions In VPP
    [Teardown]    Execute VPP Command    ${up}    bng_punt policer protocol dhcpv4 rate 20000 burst 2000

A Population Under Monkey Testing Comes Back Whole
    [Documentation]    osvbng #663: ${soak} dual-stack subscribers, half
    ...    IPoE and half PPPoE, held for ${soak-minutes} minutes while
    ...    bngblaster's monkey testing ends and restarts their sessions
    ...    at random: a PPPoE session cleared, ended with and without a
    ...    PADT, sent an LCP Terminate-Request, its IPCP and IP6CP
    ...    opened and closed apart; an IPoE session cleared, its DHCPv4
    ...    and DHCPv6 released and restarted apart (bbl_session.c, one
    ...    action in 256 for each session every 1.337 s). The memory of
    ...    every program and the session counts of bngblaster, the
    ...    control plane and the dataplane are sampled every
    ...    ${soak-sample} s into soak-samples.json. The case holds when
    ...    neither the control plane, the agent nor VPP restarted, every
    ...    PPPoE session is back after the monkey stops, the control
    ...    plane and the dataplane hold the same sessions, stopping
    ...    every subscriber at the stop rate leaves neither with one,
    ...    and starting them again brings the whole population back. What the memory did is the
    ...    measurement.
    [Tags]    slow    soak
    Skip If    ${soak-minutes} == 0    no soak asked for (-v soak-minutes:120)
    ${template} =    Get File    ${CURDIR}/config/subscribers/soak.json
    ${config} =    Replace String    ${template}    @COUNT@    ${soak}
    ${config} =    Replace String    ${config}    @RATE@    ${rate}
    ${config} =    Replace String    ${config}    @OUTSTANDING@    ${outstanding}
    ${config} =    Replace String    ${config}    @TRAFFIC@    ${soak-traffic}
    Create File    ${CURDIR}/waves/soak-${soak}.json    ${config}
    ${window} =    Evaluate    int(${soak} / ${rate} * 6) + 120
    ${before} =    Memory Sample
    ${shed0} =    Frames Shed Toward The UP
    Start BNG Blaster In Background    ${subscribers}    /waves/soak-${soak}.json
    Wait For Sessions Established    ${subscribers}    ${soak}    timeout=${window}s
    Wait Until Keyword Succeeds    ${window}s    1s    Wave Should Be In VPP    mixed    ${soak}
    ${lives} =    Program Lives
    ${full} =    Soak Sample    0
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    monkey-start
    Should Be Equal As Integers    ${rc}    0    monkey-start: ${out}
    ${rounds} =    Evaluate    max(int(${soak-minutes} * 60 / ${soak-sample}), 1)
    FOR    ${round}    IN RANGE    1    ${rounds} + 1
        Sleep    ${soak-sample}s    the monkey at work
        Soak Sample    ${round}
        ${now} =    Program Lives
        Should Be Equal    ${now}    ${lives}    a program restarted under the monkey, round ${round}
        # The monkey releases an IPoE session's DHCPv4 and DHCPv6 apart
        # and bngblaster 0.9.30 starts neither again, so about one IPoE
        # client in eight has no lease after five minutes and stays so.
        # Restarting the IPoE half each round brings them back: the
        # soak keeps its IPoE half, and the box takes a reconnect of
        # every IPoE subscriber on top of the monkey.
        Restart The IPoE Half
    END
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    monkey-stop
    Should Be Equal As Integers    ${rc}    0    monkey-stop: ${out}
    # A PPPoE session the monkey ended reconnects by itself, so the
    # dataplane holds every one again. An IPoE session does not: the
    # monkey releases DHCPv4 and DHCPv6 apart, bngblaster 0.9.30 starts
    # neither again by itself, and it goes on counting a session with
    # no lease as established. So what is asked here is what the box
    # can answer for: every PPPoE session back, the control plane and
    # the dataplane holding the same sessions, nothing left when the
    # whole population is stopped at the stop rate, and the whole
    # population up again when it is started.
    ${half} =    Evaluate    int(${soak} / 2)
    ${back-window} =    Evaluate    ${window} + 300
    ${pppoe_back} =    Run Keyword And Return Status    Wait For PPPoE Sessions In VPP    ${up}    ${half}    ${back-window}s
    # The IPoE half is brought back once more with the monkey stopped,
    # and the stop waits until the dataplane holds every one of them,
    # which it does only when every client has come back: no release
    # of a paced restart is policed, so no session outlives its client
    # to be counted in its place.
    Restart The IPoE Half
    ${ipoe_back} =    Run Keyword And Return Status    Wait Until Keyword Succeeds    ${back-window}s    2s
    ...    IPoE Sessions In VPP Should Number    ${half}
    ${agree} =    Run Keyword And Return Status    Wait Until Keyword Succeeds    60s    2s    Control Plane And Dataplane Should Agree
    ${end} =    Soak Sample    ${rounds + 1}
    ${flapped} =    BNG Blaster Counter    ${subscribers}    sessions-flapped
    # The whole population stopped at the stop rate, by bngblaster's
    # clean stop, and started again by a second run of the same
    # configuration. Not `session-stop`: it sends every release in one
    # burst at no rate, and 20,000 at once is five times the punt
    # policers' burst, so the DHCP releases past it are policed and
    # about half the IPoE sessions stay until their leases run out
    # (seen here, 2026-12-14). That is the policer doing what it is
    # set to, not what this case asks about.
    ${stop-window} =    Evaluate    int(${soak} / ${rate} * 2) + 120
    ${stopped} =    Run Keyword And Return Status    Stop BNG Blaster    ${subscribers}    ${stop-window}s
    IF    not ${stopped}
        Docker Exec    ${subscribers}    sh -c "kill -9 $(pidof bngblaster) 2>/dev/null; true"
    END
    ${emptied} =    Run Keyword And Return Status    Wait For Release    mixed    ${stop-window}s
    # The control plane's count includes a session that is ending,
    # which with RADIUS waits for its Stop to be acknowledged: 38 and
    # 532 of 20,000 were still TERMINATING at the instant the dataplane
    # was empty. They get the stop window to finish.
    Run Keyword And Ignore Error    Wait Until Keyword Succeeds    ${stop-window}s    2s    Control Plane Should Hold No Session
    ${stale} =    Subscriber Session Count    ${cp}
    # What stayed is listed while it is still there: the second start
    # below takes the same subscribers' sessions over.
    IF    ${stale} > 0 or not ${emptied}
        ${rc}    ${left} =    Run And Return Rc And Output    docker exec ${cp} osvbng show subscribers 2>/dev/null | head -60
        Log    left after the stop, on the control plane:\n${left}    console=yes
        ${left} =    Execute VPP Command    ${up}    show bng_ipoe sessions
        Log    left after the stop, bng_ipoe:\n${left}    console=yes
        ${left} =    Execute VPP Command    ${up}    show bng_pppoe sessions
        Log    left after the stop, bng_pppoe:\n${left}    console=yes
    END
    Start BNG Blaster In Background    ${subscribers}    /waves/soak-${soak}.json
    ${back} =    Run Keyword And Return Status    Wait Until Keyword Succeeds    ${window}s    2s
    ...    Wave Should Be In VPP    mixed    ${soak}
    ${again} =    Soak Sample    ${rounds + 2}
    ${stopped} =    Run Keyword And Return Status    Stop BNG Blaster    ${subscribers}    ${stop-window}s
    IF    not ${stopped}
        Docker Exec    ${subscribers}    sh -c "kill -9 $(pidof bngblaster) 2>/dev/null; true"
    END
    ${released} =    Run Keyword And Return Status    Wait For Release    mixed    ${stop-window}s
    ${shed1} =    Frames Shed Toward The UP
    Sleep    10s    the CP's journal and Redis settle after the last release
    ${after} =    Memory Sample
    # The same population at the start and after the monkey: what each
    # program holds more of is what the churn cost it.
    ${grown} =    Evaluate    {k.rsplit("_", 1)[0]: ($again["memory"][k] - $full["memory"][k]) * (1024 if k.endswith("_kib") else 1) for k in $again["memory"]}
    ${kept} =    Evaluate    {k.rsplit("_", 1)[0]: ($after[k] - $before[k]) * (1024 if k.endswith("_kib") else 1) for k in $after}
    ${whole} =    Evaluate    $again["cp_sessions"] == int($soak) and $again["vpp_ipoe"] == ${half} and $again["vpp_pppoe"] == ${half}
    ${result} =    Create Dictionary    protocol=soak    count=${soak}    rate=${rate}    aaa=${aaa}    minutes=${soak-minutes}    traffic_pps=${soak-traffic}
    ...    sessions_flapped=${flapped}    pppoe_back=${pppoe_back}    ipoe_back=${ipoe_back}    agree=${agree}    emptied=${emptied}    stale_on_cp=${stale}    back=${back}    whole=${whole}    released=${released}    frames_shed=${{ $shed1 - $shed0 }}
    ...    before=${before}    full=${full}    end=${end}    again=${again}    after=${after}
    ...    grown_under_the_monkey_bytes=${grown}    not_returned_bytes=${kept}
    Log    soak ${soak}: ${result}    console=yes
    Record Result    ${result}
    Should Be True    ${pppoe_back}    not every PPPoE session was back in the dataplane ${back-window} s after the monkey stopped: ${end}
    Should Be True    ${ipoe_back}    not every IPoE session was back in the dataplane ${back-window} s after the monkey stopped and its group was restarted: ${end}
    Should Be True    ${agree}    the control plane and the dataplane hold different sessions after the monkey: ${end}
    Should Be True    ${emptied}    sessions left in the dataplane after every subscriber stopped
    Should Be Equal As Integers    ${stale}    0    the control plane holds ${stale} sessions after every subscriber stopped
    Should Be True    ${back} and ${whole}    the population did not come back whole after the monkey: ${again}
    Should Be True    ${released}    sessions left in the dataplane after the release

*** Keywords ***
Program Lives
    [Documentation]    What says a program restarted: when the control
    ...    plane's and the user plane's containers started, and the
    ...    process ids of the agent and VPP inside the latter.
    ${cp_started} =    Host Should Succeed    docker inspect -f "{{.State.StartedAt}}" ${cp}
    ${up_started} =    Host Should Succeed    docker inspect -f "{{.State.StartedAt}}" ${up}
    ${top} =    Host Should Succeed    docker top ${up} -o pid,comm
    ${pids} =    Evaluate    " ".join(sorted(l.split()[1] + ":" + l.split()[0] for l in $top.splitlines()[1:] if l.split()[1] == "osvbng-up" or l.split()[1].startswith("vpp")))
    RETURN    ${cp_started} ${up_started} ${pids}

Restart The IPoE Half
    [Documentation]    Every IPoE subscriber of the soak reconnects, one
    ...    of its ten session groups a second (soak.json). bngblaster's
    ...    `session-restart` releases a whole group in one burst at no
    ...    rate, and the IPoE half as one group was 10,000 releases in a
    ...    second, five times the punt policers' burst: about 4,600 of
    ...    them were policed, as the policers are set to, each leaving
    ...    its session on the box until its client's next DISCOVER took
    ...    it over, and a stop that came before a client was back left
    ...    that session established with nobody to release it (osvbng
    ...    #665: two to six of 20,000 at first, 3,819 once the case
    ...    restarted and stopped seven seconds apart). A group is a
    ...    twentieth of ${soak}, under the burst at the default.
    FOR    ${group}    IN RANGE    1    11
        ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    session-restart session-group-id ${group}
        Should Be Equal As Integers    ${rc}    0    session-restart: ${out}
        Sleep    1s    one group's releases at a time
    END

Control Plane Should Hold No Session
    ${on_cp} =    Subscriber Session Count    ${cp}
    Should Be Equal As Integers    ${on_cp}    0    the control plane holds ${on_cp} sessions

Control Plane And Dataplane Should Agree
    [Documentation]    The control plane's established sessions number
    ...    what bng_ipoe and bng_pppoe hold between them.
    ${on_cp} =    Subscriber Session Count    ${cp}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions summary
    ${n} =    Get Regexp Matches    ${out}    (\\d+) session\\(s\\)    1
    Should Not Be Empty    ${n}    bng_ipoe did not answer: ${out}
    ${pppoe} =    PPPoE Sessions In VPP    ${up}
    Should Be True    ${on_cp} == ${n}[0] + ${pppoe}    the control plane holds ${on_cp}, the dataplane ${n}[0] IPoE and ${pppoe} PPPoE

Soak Sample
    [Documentation]    One sample of the soak into soak-samples.json
    ...    beside the log: the memory, and the sessions as bngblaster,
    ...    the control plane and the dataplane count them. Counts alone,
    ...    never a walk of the sessions.
    [Arguments]    ${round}
    ${memory} =    Memory Sample
    ${established} =    BNG Blaster Counter    ${subscribers}    sessions-established
    ${flapped} =    BNG Blaster Counter    ${subscribers}    sessions-flapped
    ${on_cp} =    Subscriber Session Count    ${cp}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions summary
    ${n} =    Get Regexp Matches    ${out}    (\\d+) session\\(s\\)    1
    Should Not Be Empty    ${n}    bng_ipoe did not answer: ${out}
    ${pppoe} =    PPPoE Sessions In VPP    ${up}
    ${at} =    Get Time    epoch
    ${sample} =    Create Dictionary    round=${round}    at=${at}    memory=${memory}
    ...    blaster_established=${{ int($established) }}    blaster_flapped=${{ int($flapped) }}
    ...    cp_sessions=${{ int($on_cp) }}    vpp_ipoe=${{ int($n[0]) }}    vpp_pppoe=${{ int($pppoe) }}
    ${path} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "soak-samples.json")    modules=os
    ${exists} =    Run Keyword And Return Status    File Should Exist    ${path}
    ${samples} =    Run Keyword If    ${exists}    Evaluate    json.load(open($path))    modules=json
    ...    ELSE    Create List
    Append To List    ${samples}    ${sample}
    Evaluate    json.dump($samples, open($path, "w"), indent=2)    modules=json
    Log    soak round ${round}: ${sample}    console=yes
    RETURN    ${sample}

Write Churn Config
    [Documentation]    One population of the churn case: ${churn}
    ...    subscribers whose MACs carry ${macmod}, started at ${rate} a
    ...    second and stopped at ${stoprate}.
    [Arguments]    ${name}    ${macmod}    ${autostart}    ${stoprate}
    ${config} =    Get File    ${CURDIR}/config/subscribers/churn.json
    ${config} =    Replace String    ${config}    @COUNT@    ${churn}
    ${config} =    Replace String    ${config}    @RATE@    ${rate}
    ${config} =    Replace String    ${config}    @STOPRATE@    ${stoprate}
    ${config} =    Replace String    ${config}    @OUTSTANDING@    ${outstanding}
    ${config} =    Replace String    ${config}    @MACMOD@    ${macmod}
    ${config} =    Replace String    ${config}    @AUTOSTART@    ${autostart}
    Create File    ${CURDIR}/waves/churn-${name}.json    ${config}

Arriving Population Should Take Commands
    [Documentation]    The arriving bngblaster is past its start-up:
    ...    test-info says running once its main loop does, which is
    ...    when it takes a command that changes sessions.
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    test-info
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${status} =    Evaluate    json.loads($out)["test-info"]["status"]    modules=json
    Should Be Equal    ${status}    running    the arriving bngblaster is ${status}

Leaving Population Should Be Established
    ${out} =    Docker Exec Should Succeed    ${subscribers}    bngblaster-cli /tmp/leaving.sock session-counters
    ${established} =    Evaluate    json.loads($out)["session-counters"].get("sessions-established", 0)    modules=json
    Should Be Equal As Integers    ${established}    ${churn}    ${established} of the leaving ${churn} established

IPoE Sessions In VPP Should Number
    [Arguments]    ${count}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions summary
    ${n} =    Get Regexp Matches    ${out}    (\\d+) session\\(s\\)    1
    Should Not Be Empty    ${n}    bng_ipoe did not answer: ${out}
    Should Be Equal As Integers    ${n}[0]    ${count}    ${n}[0] IPoE sessions in VPP for ${count}

Subscriber Session Count
    [Documentation]    The established sessions on the control plane, from
    ...    its own counts (subscriber-management/statistics/sessions).
    [Arguments]    ${cp}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${cp} osvbng show /subscriber-management/statistics/sessions 2>/dev/null
    ${counts} =    Get Regexp Matches    ${out}    count: (\\d+)    1
    ${total} =    Evaluate    sum(int(c) for c in $counts)
    RETURN    ${total}

Ramp
    [Documentation]    Every wave of ${waves} in turn until one does not
    ...    hold; the results of each, held or not, in the results file.
    ...    The case passes when the first wave holds: a ceiling above it
    ...    is a measurement, not a failure.
    [Arguments]    ${protocol}
    # Spaces or underscores: make's ROBOT_ARGS does not carry a quoted
    # space through.
    @{counts} =    Split String    ${waves.replace("_", " ")}
    ${held} =    Create List
    FOR    ${count}    IN    @{counts}
        ${result} =    Wave    ${protocol}    ${count}
        Record Result    ${result}
        IF    not ${result}[held]    BREAK
        Append To List    ${held}    ${count}
    END
    Should Not Be Empty    ${held}    no ${protocol} wave held, the first was ${counts}[0]
    Log    ${protocol}: held ${held}    console=yes

Wave
    [Documentation]    One wave of ${count} subscribers at ${rate} a
    ...    second: its configuration written for bngblaster, the memory
    ...    sampled before, at full and after the release.
    [Arguments]    ${protocol}    ${count}
    ${template} =    Get File    ${CURDIR}/config/subscribers/${protocol}.json
    ${config} =    Replace String    ${template}    @COUNT@    ${count}
    ${config} =    Replace String    ${config}    @RATE@    ${rate}
    ${config} =    Replace String    ${config}    @OUTSTANDING@    ${outstanding}
    Create File    ${CURDIR}/waves/${protocol}-${count}.json    ${config}
    ${before} =    Memory Sample
    ${handoffs0} =    CGNAT Pool Field    ${up}    1    handoffs
    ${shed0} =    Frames Shed Toward The UP
    ${acct0} =    Accounting Counts
    # The window: the wave at its rate six times over, and two minutes
    # for the last retries. Holding means every session establishes; the
    # time it took is the measurement, and at 50,000 the rate has fallen
    # to about half what was offered.
    ${window} =    Evaluate    int(${count} / ${rate} * 6) + 120
    ${start} =    Get Time    epoch
    Start BNG Blaster In Background    ${subscribers}    /waves/${protocol}-${count}.json
    ${complete} =    Run Keyword And Return Status
    ...    Wait For Sessions Established    ${subscribers}    ${count}    timeout=${window}s
    # A PPPoE session is established when its NCPs are open, with or
    # without a delegated prefix, which its client asks for after them.
    # Where the prefix is an upstream server's the wave is full, and
    # holds, only when every subscriber has one: nothing else here
    # says the server was reached.
    ${answered} =    Set Variable    ${True}
    IF    '${protocol}' in ('pppoe-relay', 'pppoe-proxy')
        ${answered} =    Run Keyword And Return Status    Wait Until Keyword Succeeds    60s    1s
        ...    Delegated Prefixes Should Number    ${count}
    END
    ${full_at} =    Get Time    epoch
    # bngblaster's sessions are up when the control plane has answered
    # them; the user plane forwards for one when it has installed it,
    # which a ramp at this rate finishes later. The wave is held, and
    # stopped, only once the dataplane holds every session and, for a
    # NAT wave, every mapping.
    ${installed} =    Run Keyword And Return Status    Wait Until Keyword Succeeds    ${window}s    1s
    ...    Wave Should Be In VPP    ${protocol}    ${count}
    ${installed_at} =    Get Time    epoch
    ${seconds_to_installed} =    Evaluate    ${installed_at} - ${start} if ${installed} else None
    ${established} =    BNG Blaster Counter    ${subscribers}    sessions-established
    ${delegated} =    BNG Blaster Counter    ${subscribers}    dhcpv6-sessions-established
    ${full} =    Memory Sample
    # With the wave held: what a full show of the subscribers costs the
    # control plane at this size (YCLI-12). After the memory sample, so
    # the shows' garbage is not in it.
    ${show} =    Show Cost
    Log    ${protocol} ${count}: a full show of the subscribers: ${show}    console=yes
    ${mappings} =    CGNAT Pool Field    ${up}    1    mappings
    ${heap} =    Execute VPP Command    ${up}    show memory main-heap
    Log    ${protocol} ${count}: VPP main heap at full:\n${heap}    console=yes
    IF    not ${complete}
        ${rc}    ${counters} =    BNG Blaster CLI Command    ${subscribers}    session-counters
        Log    ${protocol} ${count} did not complete: ${counters}    console=yes
        ${errors} =    Execute VPP Command    ${up}    show errors
        Log    ${errors}    console=yes
    END
    # The clean stop releases every session at the stop rate before it
    # writes the report: the wave at its rate twice over, and two
    # minutes. Past that it is killed, so the next wave starts on a
    # free access port, and the wave has no setup rate of its own.
    ${stop-window} =    Evaluate    int(${count} / ${rate} * 2) + 120
    ${stop_at} =    Get Time    epoch
    ${stopped} =    Run Keyword And Return Status    Stop BNG Blaster    ${subscribers}    ${stop-window}s
    IF    not ${stopped}
        Log    ${protocol} ${count}: bngblaster's clean stop did not finish in ${stop-window} s, killed    console=yes
        Docker Exec    ${subscribers}    sh -c "kill -9 $(pidof bngblaster) 2>/dev/null; true"
    END
    ${setup_rate} =    Run Keyword If    ${stopped}    Report Field    ${subscribers}    $r.get("setup-rate-cps-avg", 0)
    ...    ELSE    Set Variable    ${None}
    # The release window is the stop window again from the clean stop's
    # end: every release has reached the CP by then, and the dataplane
    # drains what the CP deleted at the UP's apply rate (the time it
    # took is the measurement).
    ${released} =    Run Keyword And Return Status    Wait For Release    ${protocol}    ${stop-window}s
    ${released_at} =    Get Time    epoch
    # A wave carries no traffic: every packet of a mapped subscriber
    # that cgnat-in2out sees is DHCP to this node, which is passed on
    # the worker it arrived on. One handed to the mapping's owner
    # crossed a frame queue that drops when it is full, and a
    # DHCPRELEASE dropped there left its session to its lease.
    ${handoffs1} =    CGNAT Pool Field    ${up}    1    handoffs
    ${handed} =    Evaluate    ${handoffs1} - ${handoffs0}
    # Every frame the control plane wrote for a subscriber left for the
    # user plane (ADR 0010's amendment of 2026-12-10): one shed from
    # the send queue is a reply its subscriber waits a retry for, a
    # CHAP Success ten seconds.
    ${shed1} =    Frames Shed Toward The UP
    ${shed} =    Evaluate    ${shed1} - ${shed0}
    ${seconds_to_released} =    Evaluate    ${released_at} - ${stop_at} if ${released} else None
    # With RADIUS, every subscriber has one Start and one Stop at the
    # server (rfc2866 5.1) by the end of the release window.
    ${accounted} =    Set Variable    ${True}
    IF    '${aaa}' == 'radius'
        ${accounted} =    Run Keyword And Return Status    Wait Until Keyword Succeeds    ${stop-window}s    5s
        ...    Accounting Should Have Grown By    ${acct0}    ${count}
    END
    ${acct} =    Accounting Counts
    Sleep    10s    the CP's journal and Redis settle after the last release
    ${after} =    Memory Sample
    ${seconds} =    Evaluate    ${full_at} - ${start}
    # Each figure in bytes: the KiB of a resident set times 1024.
    ${per} =    Evaluate    {k.rsplit("_", 1)[0]: round(($full[k] - $before[k]) * (1024 if k.endswith("_kib") else 1) / max(int($established), 1)) for k in $full}
    ${kept} =    Evaluate    {k.rsplit("_", 1)[0]: ($after[k] - $before[k]) * (1024 if k.endswith("_kib") else 1) for k in $after}
    # A NAT wave's subscribers each hold a mapping at full; every other
    # wave's hold none.
    ${mapped} =    Evaluate    int($mappings) == (int($count) if $protocol.endswith("-nat") else 0)
    ${held} =    Evaluate    bool($complete and $installed and $released and $accounted and $mapped and $answered and $handed == 0 and $shed == 0)
    ${starts} =    Evaluate    $acct[0] - $acct0[0]
    ${stops} =    Evaluate    $acct[1] - $acct0[1]
    ${result} =    Create Dictionary    protocol=${protocol}    count=${count}    rate=${rate}    aaa=${aaa}    outstanding=${outstanding}
    ...    accounting_starts=${starts}    accounting_stops=${stops}
    ...    held=${held}    established=${established}    dhcpv6_established=${delegated}    released=${released}    nat_mappings=${mappings}    nat_handoffs=${handed}    frames_shed=${shed}
    ...    seconds_to_full=${seconds}    seconds_to_installed=${seconds_to_installed}    setup_rate_cps_avg=${setup_rate}
    ...    seconds_to_released=${seconds_to_released}
    ...    before=${before}    full=${full}    after=${after}    show=${show}
    ...    per_subscriber_bytes=${per}    not_returned_bytes=${kept}
    Log    ${protocol} ${count}: ${result}    console=yes
    RETURN    ${result}

Wave Should Be In VPP
    [Documentation]    The dataplane holds the wave: ${count} sessions
    ...    of its protocols between them and, for a NAT wave, a mapping
    ...    for each. Counts alone, never a walk of the sessions.
    [Arguments]    ${protocol}    ${count}
    IF    '${protocol}' in ('l2tp', 'lns')
        ${calls} =    L2TP Sessions Of Tunnels In VPP    ${up}
        Should Be Equal As Integers    ${calls}    ${count}    ${calls} L2TP sessions in VPP's tunnels for ${count}
        RETURN
    END
    ${ipoe} =    Set Variable    0
    ${pppoe} =    Set Variable    0
    IF    not '${protocol}'.startswith('pppoe')
        ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions summary
        ${n} =    Get Regexp Matches    ${out}    (\\d+) session\\(s\\)    1
        Should Not Be Empty    ${n}    bng_ipoe did not answer: ${out}
        ${ipoe} =    Set Variable    ${n}[0]
    END
    IF    '${protocol}' in ('pppoe', 'pppoe-relay', 'pppoe-proxy', 'mixed', 'vxlan')
        ${pppoe} =    PPPoE Sessions In VPP    ${up}
    END
    Should Be True    ${ipoe} + ${pppoe} == ${count}    ${ipoe} IPoE and ${pppoe} PPPoE sessions in VPP for ${count}
    IF    '${protocol}'.endswith('-nat')
        CGNAT Pool Field Should Be    ${up}    1    mappings    ${count}
    END

Wait For Release
    [Documentation]    Every session of the wave gone from the dataplane
    ...    within ${window} of the end of bngblaster's stop.
    [Arguments]    ${protocol}    ${window}
    IF    '${protocol}' in ('l2tp', 'lns')
        Wait Until Keyword Succeeds    ${window}    2s    No L2TP Sessions In VPP's Tunnels
    END
    IF    '${protocol}' in ('pppoe', 'pppoe-relay', 'pppoe-proxy', 'mixed', 'vxlan')
        Wait For PPPoE Sessions Gone From VPP    ${up}    ${window}
    END
    IF    '${protocol}' in ('ipoe', 'ipoe-nat', 'mixed', 'vxlan', 'relay', 'proxy')
        Wait Until Keyword Succeeds    ${window}    2s    No IPoE Sessions In VPP
    END
    IF    '${protocol}' == 'ipoe-nat'
        Wait Until Keyword Succeeds    ${window}    2s    CGNAT Pool Field Should Be    ${up}    1    mappings    0
    END

Frames Shed Toward The UP
    [Documentation]    The frames the control plane's send queue toward
    ...    the user plane shed since it started, from its drops list;
    ...    zero while the reason is not there.
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${cp} osvbng show /subscriber-management/drops 2>/dev/null
    ${n} =    Get Regexp Matches    ${out}    reason: frame to the user plane dropped: send queue full\\s+count: (\\d+)    1
    IF    not $n    RETURN    ${0}
    RETURN    ${{ int($n[0]) }}

Delegated Prefixes Should Number
    [Arguments]    ${count}
    ${n} =    BNG Blaster Counter    ${subscribers}    dhcpv6-sessions-established
    Should Be Equal As Integers    ${n}    ${count}    ${n} of ${count} subscribers hold a delegated prefix

No L2TP Sessions In VPP's Tunnels
    ${calls} =    L2TP Sessions Of Tunnels In VPP    ${up}
    Should Be Equal As Integers    ${calls}    0    ${calls} L2TP sessions left in VPP's tunnels

No IPoE Sessions In VPP
    [Documentation]    The count alone (`summary`): the full listing
    ...    walks every session with VPP's workers stopped, and polling
    ...    it beside 50,000 sessions dropped frames at the access port.
    IPoE Sessions In VPP Should Number    0

Accounting Counts
    [Documentation]    The Starts and the Stops in FreeRADIUS's detail
    ...    files, two zeros when the waves run without RADIUS.
    IF    '${aaa}' != 'radius'    RETURN    ${{ (0, 0) }}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${freeradius} sh -c "cat /var/log/freeradius/radacct/*/detail-* 2>/dev/null | grep -c 'Acct-Status-Type = Start'; cat /var/log/freeradius/radacct/*/detail-* 2>/dev/null | grep -c 'Acct-Status-Type = Stop'"
    @{n} =    Split To Lines    ${out}
    RETURN    ${{ (int($n[0]), int($n[1])) }}

Accounting Should Have Grown By
    [Arguments]    ${base}    ${count}
    ${now} =    Accounting Counts
    ${starts} =    Evaluate    $now[0] - $base[0]
    ${stops} =    Evaluate    $now[1] - $base[1]
    Should Be True    ${starts} >= ${count} and ${stops} >= ${count}    ${starts} Starts and ${stops} Stops for ${count} subscribers

Memory Sample
    ${out} =    Host Should Succeed    ${sample} ${cp} ${redis} ${up}
    ${mem} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${mem}

Show Cost
    [Documentation]    Three shows of the subscribers from the CLI in the
    ...    CP's container, one after another, and then three of the
    ...    whole list (`-all`): the rows printed, the time a show takes
    ...    and the CPU the CP process itself spent on one
    ...    (tests/lib/show-cost.py; YCLI-9 and YCLI-12, context
    ...    research/yang-rendered-cli.md). The first is an operator's
    ...    first screen, a thousand rows whatever the list holds (osvbng
    ...    #785), and is what must not grow with the wave; the second is
    ...    every row, read a page at a time. A measurement, recorded
    ...    with the wave: it fails nothing, and a show that could not be
    ...    made is recorded as that.
    ${cost} =    Create Dictionary
    # The CLI built on this host, for the show's time with no docker
    # between it and its output (show-cost.py, OSVBNG_CLI).
    ${dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${built} =    Run Keyword And Return Status    File Should Exist    ${dir}/osvbng-cli
    IF    not ${built}
        ${rc}    ${out} =    Run And Return Rc And Output    cd ${CURDIR}/../.. && CGO_ENABLED=0 go build -o ${dir}/osvbng-cli ./cmd/osvbng 2>&1
        Should Be Equal As Integers    ${rc}    0    the CLI did not build on the host: ${out}
    END
    FOR    ${name}    ${flags}    IN    first-screen    ${EMPTY}    all    -all
        ${rc}    ${out} =    Run And Return Rc And Output    sudo OSVBNG_CLI=${dir}/osvbng-cli python3 ${show-cost} ${cp} 3 ${flags} 2>&1
        ${one} =    Run Keyword If    ${rc} == 0    Evaluate    json.loads($out.strip().splitlines()[-1])    modules=json
        ...    ELSE    Create Dictionary    error=${out}
        Set To Dictionary    ${cost}    ${name}=${one}
    END
    # Where the CP spends a show of every row, by name: its CPU profile
    # over twenty seconds of them (profile.yml; the CP is on the
    # management network at the address the first case gave it), kept
    # beside the log. Read, not judged.
    ${sessions} =    Evaluate    $cost['all'].get('rows', 0)
    ${file} =    Set Variable    ${dir}/show-all-${sessions}.pb.gz
    ${prof} =    Start Process    curl    -sf    -o    ${file}    http://172.31.100.10:6060/debug/pprof/profile?seconds\=20
    Run And Return Rc And Output    sudo python3 ${show-cost} ${cp} 4 -all 2>&1
    ${r} =    Wait For Process    ${prof}    timeout=60s
    ${rc}    ${top} =    Run And Return Rc And Output    go tool pprof -top -cum -nodecount=70 ${file} 2>&1
    Log    the control plane over shows of every one of ${sessions} rows:\n${top}    console=yes
    RETURN    ${cost}

Record Result
    [Arguments]    ${result}
    ${path} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "scale-results.json")    modules=os
    ${exists} =    Run Keyword And Return Status    File Should Exist    ${path}
    ${results} =    Run Keyword If    ${exists}    Evaluate    json.load(open($path))    modules=json
    ...    ELSE    Create List
    Append To List    ${results}    ${result}
    Evaluate    json.dump($results, open($path, "w"), indent=2)    modules=json

Compose Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${compose} ${command} 2>&1
    Should Be Equal As Integers    ${rc}    0    docker compose ${command}: ${out}
    RETURN    ${out}

Deploy Box
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Run And Return Rc And Output    ${compose} down -v
    # `down -v` skips a volume Compose did not create itself: one made
    # by hand under the project's name carried the control plane's
    # journal, and another suite's configuration with it, from run to
    # run on the old mlx5 host.
    Run And Return Rc And Output    docker volume rm osvbng_cp-data osvbng_up-data
    Host Should Succeed    ${hw} reset
    Create Directory    ${CURDIR}/waves
    Create Host Bridge    ${bridge}
    Host Should Succeed    ${hw} segment ${bridge}
    Deploy Topology    ${lab-file}

Destroy Box
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    ${keep} =    Lab Is Kept
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${container}    IN    ${cp}    ${up}    ${redis}
        Run And Return Rc And Output    docker logs ${container} > ${TEST_LOG_DIR}/${lab-name}-${container}.log 2>&1
    END
    IF    not ${keep}    Run And Return Rc And Output    ${compose} down -v
    Destroy Topology    ${lab-file}
    Delete Host Bridge    ${bridge}
    IF    not ${keep}    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset
