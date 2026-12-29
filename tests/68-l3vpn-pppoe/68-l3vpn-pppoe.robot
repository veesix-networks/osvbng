# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
PPPoE subscribers in a VRF on an MPLS L3VPN, through everything that can
restart under them (osvbng #585's report; ADR 0057, ADR 0118).

tests/25 proves the L3VPN with IPoE subscribers from a pool and
tests/13 proves RADIUS's static address and tagged Framed-Route in the
default instance. Nothing ran the two together, and nothing killed
anything on a provider edge: a restarted VPP never got its VPN labels
back, in 1.0.0 too, and no suite saw it. This is that deployment as one
suite: tests/25's core (two members behind a P and a PE, LDP, iBGP
VPNv4 and VPNv6), three PPPoE sessions in VRF customer-a by RADIUS
(config/freeradius/authorize), srg-1 handing every session's routes to
FRR, the members redistributing SUBSCRIBER through SESSION-ROUTES.

The blaster's network side is in the PE's VRF, and user2's address is
in no pool: its flows run only while its /32 is a VPN route from the
member holding the group. So "every flow verified" is the proof of the
routes as well as of the labels, in both families.

Each restart case kills one thing on the member active for the group
and asserts what an operator needs: no session flaps, the routes are at
the PE from the member holding the group and every flow runs again.

What each kill does to the group is known and asserted, and it is the
event the case waits on (ADR 0046, ADR 0066; measured on tests/69's
lab, the same core, 2026-12-19):

- bgpd: its routes leave the kernel with it, VRF customer-a has no
  dynamic route, and the CP promotes up2 65 ms after the kill (TR-459
  4.4.5 trigger 7).
- zebra: the kernel keeps its routes and up1 forwards on until
  watchfrr restarts every daemon, 5 s later by its own timer; the CP
  promotes up2 0.35 s after that.
- VPP, older than its healthy life: the kernel devices and routes stay
  (ADR 0120), the routing stack is told nothing and the group does not
  move.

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
Resource            ../l3vpn.robot

Suite Setup         Deploy L3VPN PPPoE Lab
Suite Teardown      Destroy L3VPN PPPoE Lab

*** Variables ***
${lab-name}         osvbng-l3vpn-pppoe
${lab-file}         ${CURDIR}/68-l3vpn-pppoe.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${p1}               clab-${lab-name}-p1
${pe}               clab-${lab-name}-pe
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${session-count}    3
# IPv4, IPv6 and IPv6PD, each both ways, of every session.
${flows}            6
${vrf}              customer-a
${rd}               65000:100
${pool}             192.168.123.0/24
${demux-node}       linux-cp-mpls-vrf-demux
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${lo-pe}            10.254.0.100
# config/freeradius/authorize: user2's address in no pool and its block
# tagged 100, user3's block tagged 200; SESSION-ROUTES' local
# preferences for them.
${static-address}   198.51.100.7/32
${route-tag-100}    192.0.2.64/29
${route-tag-200}    192.0.2.128/29

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

The VPN Families Are Established From Both Members
    FOR    ${family}    IN    ipv4    ipv6
        Wait For Core VPN Peer Established    ${pe}    ${lo-up1}    family=${family}
        Wait For Core VPN Peer Established    ${pe}    ${lo-up2}    family=${family}
    END
    Wait Until Keyword Succeeds    60s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up1}    200

# --- The subscribers ---

PPPoE Subscribers Come Online In The VRF Through RADIUS
    [Documentation]    Three PPPoE sessions, a VLAN each, authenticated
    ...    by FreeRADIUS and admitted into VRF customer-a, dual stack,
    ...    programmed on both members.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For PPPoE Sessions In VPP    ${up1}    ${session-count}
    Wait For PPPoE Sessions In VPP    ${up2}    ${session-count}

Every Session's Routes Are VPN Routes From The Active Member With The Tag's Local Preference
    [Documentation]    ADR 0118 in a VRF (OFR-1, OFR-5, FR-14, FR-15):
    ...    user2's address, in no pool, and the two Framed-Routes leave
    ...    VRF customer-a as VPN-IPv4 routes under the instance's RD,
    ...    from up1 alone: the untagged /32 at the default local
    ...    preference, the block tagged 100 at 50 and the block tagged
    ...    200 at 200, as SESSION-ROUTES says. up2, backup, writes no
    ...    subscriber route.
    The Session Routes Should Be At The PE From    ${lo-up1}
    Subscriber Kernel Routes Should Number    ${up2}    0

Every Flow Runs Both Ways In Both Families Through The VPN
    [Documentation]    bngblaster verifies IPv4, IPv6 and IPv6PD of every
    ...    session from its access side to its network side in the PE's
    ...    VRF and back, over the label switched path; user2's, whose
    ...    address only its VPN /32 reaches, among them.
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    MPLS FIB Holds VRF Demuxes    ${up1}    2
    Wait Until Keyword Succeeds    30s    1s
    ...    Demux Dispatched Both Families    ${up1}

# --- A switchover ---

A Switchover Moves The VPN Routes With The Group And Back
    [Documentation]    TR-459 4.4.7 (rule 10): srg-1 moved to up2, the
    ...    session routes are up2's VPN routes and up1's are gone, every
    ...    flow runs through up2 and no session flaps; and back.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    The Session Routes Should Be At The PE From    ${lo-up2}
    Subscriber Kernel Routes Should Number    ${up1}    0
    Every Flow Runs Again
    Wait Until Keyword Succeeds    30s    1s
    ...    Demux Dispatched Both Families    ${up2}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    The Session Routes Should Be At The PE From    ${lo-up1}
    Every Flow Runs Again
    Verify No Session Flaps    ${subscribers}

# --- Restarts under the sessions ---

An Agent Kill On The Active Member Withdraws Nothing
    [Documentation]    ADR 0022, ADR 0118 point 8: the agent killed, VPP
    ...    forwards on, the kernel keeps the subscriber routes and FRR
    ...    keeps advertising them; the new agent adopts the dataplane
    ...    and reconciles in place. The PE's paths never leave up1.
    ${adoptions} =    Count Log Lines    ${up1}    "msg":"dataplane adopted
    Kill Agent    ${up1}
    FOR    ${i}    IN RANGE    10
        The Session Routes Are At The PE From    ${lo-up1}
        Sleep    1s    a second between ten samples of the routes
    END
    Wait For New Log Line    ${up1}    "msg":"dataplane adopted    ${adoptions}    60s
    The Session Routes Are At The PE From    ${lo-up1}
    Verify No Session Flaps    ${subscribers}

bgpd Killed On The Active Member Keeps Every Session And The Routes Return
    [Documentation]    The reporter's row "kill -9 bgpd: routes back,
    ...    session untouched": bgpd's routes leave the kernel with it,
    ...    VRF customer-a on up1 has no route from the PE and the CP
    ...    promotes up2, where the routes are at the PE with every flow
    ...    running; watchfrr restarts bgpd and the group goes home.
    Kill FRR Daemon    ${up1}    bgpd
    The Group Moves The Sessions Ride It Out And It Goes Home
    A Dead Daemon Was Restarted At Once    ${up1}    bgpd

zebra Killed On The Active Member Keeps Every Session And The Routes Return
    [Documentation]    The reporter's row "kill -9 zebra": watchfrr
    ...    restarts every daemon after zebra. The kernel keeps the
    ...    routes and up1 forwards on until that restart takes them,
    ...    and the CP promotes up2; the sessions never notice.
    Kill FRR Daemon    ${up1}    zebra
    The Group Moves The Sessions Ride It Out And It Goes Home
    A Dead Daemon Was Restarted At Once    ${up1}    zebra

VPP Killed On The Active Member Keeps Every Session And The Group
    [Documentation]    The defect of osvbng #585's report, and ADR 0120:
    ...    the kernel devices and routes outlive the VPP that died, so
    ...    the PE and the CP are told nothing, the group stays on up1
    ...    and the routes stay at the PE from it. The new VPP is
    ...    reprogrammed from the agent's mirror, sessions and all, and
    ...    has linux-cp read the kernel again (osvbng-vpp patch 0011),
    ...    so it holds both VPN labels over the VRF's tables: labelled
    ...    packets from the PE reach the sessions without bgpd being
    ...    restarted, and every flow runs.
    [Tags]    slow
    # A VPP that dies sooner is a failed relaunch and its carrier is
    # let go (vpp.HealthyLife, two minutes): the case waits for the
    # attachment to be that old, which no shorter wait can stand for.
    Wait Until Keyword Succeeds    180s    5s    Dataplane Attached Longer Than    ${up1}    125
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on
    ${bgpd} =    FRR Daemon PID    ${up1}    bgpd
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For PPPoE Sessions In VPP    ${up1}    ${session-count}
    Wait Until Keyword Succeeds    30s    1s
    ...    MPLS FIB Holds VRF Demuxes    ${up1}    2
    Every Flow Runs Again
    Verify No Session Flaps    ${subscribers}
    The Session Routes Are At The PE From    ${lo-up1}
    SRG State Should Be    ${cp}    up-lab-1    ACTIVE
    ${now} =    Count Log Lines    ${cp}    "msg":"promoted on
    Should Be Equal As Integers    ${now}    ${promotions}    the CP moved srg-1 on a VPP restart
    ${now} =    FRR Daemon PID    ${up1}    bgpd
    Should Be Equal    ${now}    ${bgpd}    bgpd was restarted on up1, which is what put the labels back before the fix
    Wait Until Keyword Succeeds    30s    1s
    ...    Demux Dispatched Both Families    ${up1}

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

*** Keywords ***
Deploy L3VPN PPPoE Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy L3VPN PPPoE Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    68-l3vpn-pppoe    ${cover-nodes}

The Session Routes Are At The PE From
    [Documentation]    The three routes RADIUS gave are the one VPN path
    ...    each, from the member, with SESSION-ROUTES' local preference.
    [Arguments]    ${member}
    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${static-address}    ${member}    100
    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${route-tag-100}    ${member}    50
    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${route-tag-200}    ${member}    200
    FOR    ${prefix}    IN    ${static-address}    ${route-tag-100}    ${route-tag-200}
        Core VPN Path Count Should Be    ${pe}    ${rd}    ${prefix}    1
    END

The Session Routes Should Be At The PE From
    [Arguments]    ${member}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    The Session Routes Are At The PE From    ${member}

Every Flow Runs Again
    [Documentation]    Each flow of each session (IPv4, IPv6 and the
    ...    delegated prefix, both ways) receives packets now, which the
    ...    cumulative verified count cannot say after an outage.
    [Arguments]    ${timeout}=90s
    Wait Until Keyword Succeeds    ${timeout}    2s
    ...    Every Session Flow Moves    ${subscribers}    ${session-count}

The Group Moves The Sessions Ride It Out And It Goes Home
    [Documentation]    After a kill on up1 that takes its routes: the CP
    ...    promotes up2, which is the event of the kill, the session
    ...    routes are at the PE from up2, every flow runs again and no
    ...    session flapped; then the operator's commit takes the group
    ...    home to up1 (held until up1 is ready, ADR 0066), the routes
    ...    follow and every flow runs through it.
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    The Session Routes Should Be At The PE From    ${lo-up2}
    Every Flow Runs Again
    Verify No Session Flaps    ${subscribers}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    timeout=120s
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    timeout=60s
    The Session Routes Should Be At The PE From    ${lo-up1}    120s
    Every Flow Runs Again
    Verify No Session Flaps    ${subscribers}
