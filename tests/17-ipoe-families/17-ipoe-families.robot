# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 35-ipoe-family-disabled with the live toggles Brandon asked for
(2026-10-24; design/dhcpv6-ipoe.md, "tests/17-ipoe-families"): three
QinQ circuits under three ipoe profiles, dual stack, v4-only and
v6-only, each with a bngblaster session asking what the profile
serves, and the scripted clients asking each profile for the family
it refuses, which is dropped by name and counted, never NAKed (ADR
0040 point 3). Then, with the dual-stack session's traffic flowing,
the profile's families are turned off and on over gNMI: the ended
family's arms leave the UP while the other keeps forwarding, the
client's next ask for the ended family is dropped and counted, and
turning it on again serves that ask and the flows return. A profile
that would serve a family its circuit does not punt is refused at the
commit (osvbng:validate ipoe-punt). The toggles are hitless for the
surviving family (no acknowledgement step: design/dhcpv6-ipoe.md,
"The family sweep").

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../dhcpclient.robot
Resource            ../dhcp6client.robot

Suite Setup         Deploy Family Lab
Suite Teardown      Destroy Family Lab

*** Variables ***
${lab-name}         osvbng-ipoe-families
${lab-file}         ${CURDIR}/17-ipoe-families.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
# Blaster's sessions in interface order: 1 dual (100/7), 2 v4-only
# (100/8), 3 v6-only (100/9); 12 flows in all (6, 2 and 4).
${sessions}         3
${flows-per-session}    4
${dual-dev}         eth1.100.7
${v4-only-dev}      eth1.100.8
${v6-only-dev}      eth1.100.9
# Blaster's first session's MAC: the scripted DHCPv6 client speaks for
# it where blaster's own client will not (see the IPv6 toggle cases).
${blaster-mac}      02:00:00:00:00:01
${mac-x}            02:00:00:00:17:01
${mac-y}            02:00:00:00:17:02
${v6-drop}          "msg":"dhcpv6 message dropped, profile serves no ipv6"
${v4-drop}          "msg":"dhcpv4 message dropped, profile serves no ipv4"

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

Each Profile Serves Its Families And The Flows Verify
    [Documentation]    ADR 0040 point 3: the dual-stack session holds an
    ...    IPv4 address, an IA_NA and an IA_PD; the v4-only one an IPv4
    ...    address alone; the v6-only one the IPv6 pair alone; every
    ...    flow of every session verifies both ways.
    # The CP's log outlives a lab-sync and an earlier run of the suite
    # on a standing lab, so its lines are counted from here (ADR 0063: a
    # case asserts what it changed).
    ${committed_before} =    Count Log Lines    ${cp}    "msg":"session committed"
    Set Suite Variable    ${committed_before}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Sessions In VPP    ${up1}    2
    Wait For IPv6 Sessions In VPP    ${up1}    2
    IPv4 Sessions In VPP Should Be Exactly    ${up1}    2
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows-per-session}
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    3    ${committed} sessions committed for three subscribers

The Refused Family Is Dropped By Name And Counted
    [Documentation]    ADR 0040 point 3 (v0 suite 35): a Solicit on the
    ...    v4-only circuit and a DISCOVER on the v6-only circuit reach
    ...    the CP (both circuits punt both protocols) and are dropped
    ...    with the profile named, no Advertise, no OFFER, no NAK, no
    ...    admission.
    ${v6drops} =    Count Log Lines    ${cp}    ${v6-drop}
    ${reply} =    Client Solicit    ${subscribers}    ${v4-only-dev}    ${mac-x}    --rapid-commit
    Reply6 Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    ${v6-drop}    ${v6drops}    5s
    Log Line Present    ${cp}    ${v6-drop}    "ac":"ac-v4"
    ${v4drops} =    Count Log Lines    ${cp}    ${v4-drop}
    ${offer} =    Client Discover    ${subscribers}    ${v6-only-dev}    ${mac-y}
    dhcpclient.Reply Should Be Silence    ${offer}
    Wait For New Log Line    ${cp}    ${v4-drop}    ${v4drops}    5s
    Log Line Present    ${cp}    ${v4-drop}    "ac":"ac-v6"
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    3    a refused family admitted a session
    Verify No Session Flaps    ${subscribers}

Clearing IPv6 On The Live Profile Ends The IPv6 Arms And Keeps IPv4 Flowing
    [Documentation]    The family sweep (design/dhcpv6-ipoe.md): the
    ...    commit retires the dual session's IA_NA and IA_PD, the UP
    ...    loses them, the IPv4 arm stays installed and its downstream
    ...    keeps arriving with no loss while the IPv6 arms end; the
    ...    client's Renew at T1 is answered with lifetimes 0 (rfc9915
    ...    18.3.4) and its next message for the family is dropped and
    ...    counted on the circuit that served it a minute ago.
    ...    bngblaster 0.9.30 ignores zero lifetimes and a status inside
    ...    the IA (bbl_dhcpv6.c, validate_ia), so it keeps renewing and
    ...    solicits again only when its own 60 s lease runs out; the
    ...    next case waits for that.
    ${loss0} =    Session Upstream Loss    ${subscribers}    1
    ${rx0} =    Session Traffic Field    ${subscribers}    1    downstream-ipv4-rx-packets
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/ipv6-off.json
    Wait For Log Line    ${cp}    "msg":"family ended by the profile"    10s    "ac":"ac-dual","profile":"dual","ipv4":true,"ipv6":false
    Wait For IPv6 Sessions In VPP    ${up1}    1
    IPv4 Sessions In VPP Should Be Exactly    ${up1}    2
    Sleep    5s    five seconds of traffic across the toggle, in which the IPv4 upstream may lose nothing
    ${loss1} =    Session Upstream Loss    ${subscribers}    1
    Should Be Equal As Integers    ${loss1}    ${loss0}    the IPv4 upstream lost packets across the IPv6 toggle
    Session Traffic Field Exceeds    ${subscribers}    1    downstream-ipv4-rx-packets    ${rx0}
    ${drops} =    Count Log Lines    ${cp}    ${v6-drop}
    Wait For New Log Line    ${cp}    ${v6-drop}    ${drops}    150s
    Log Line Present    ${cp}    ${v6-drop}    "ac":"ac-dual"

Setting IPv6 Again Serves The Next Solicit And The IPv6 Flows Return
    [Documentation]    The joining family (ADR 0040 point 2): a Solicit
    ...    from the installed session's MAC is served with no second
    ...    admission and no new session, and the arms are back on the
    ...    UP. The scripted client sends it for blaster's session, with
    ...    blaster's own address and prefix as hints (rfc9915 18.2.1;
    ...    DH6-128): bngblaster 0.9.30 never solicits again while its
    ...    Renews are answered (NoBinding included, bbl_dhcpv6.c
    ...    validate_ia), so blaster's IPv6 flows are not asserted from
    ...    here on; the UP's state and the CP's log are.
    ${na} =    Session Info Field    ${subscribers}    1    ipv6-prefix
    ${address} =    Fetch From Left    ${na}    /
    ${pd} =    Session Info Field    ${subscribers}    1    ipv6-delegated-prefix
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/ipv6-on.json
    ${committed} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${reply} =    Client Rapid Exchange    ${subscribers}    ${dual-dev}    ${blaster-mac}    --na-addr ${address} --pd-prefix ${pd}
    ${got} =    IA NA Address    ${reply}
    Should Be Equal    ${got}    ${address}    the hinted address was not honoured
    ${got} =    IA PD Prefix    ${reply}
    Should Be Equal    ${got}    ${pd}    the hinted prefix was not honoured
    Wait For IPv6 Sessions In VPP    ${up1}    2
    IPv4 Sessions In VPP Should Be Exactly    ${up1}    2
    ${after} =    Count Log Lines    ${cp}    "msg":"session committed"
    Should Be Equal As Integers    ${after}    ${committed}    the joining family committed a new session instead of joining the live one
    ${rx0} =    Session Traffic Field    ${subscribers}    1    downstream-ipv4-rx-packets
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Traffic Field Exceeds    ${subscribers}    1    downstream-ipv4-rx-packets    ${rx0}

Clearing IPv4 On The Live Profile Ends The IPv4 Arm And Keeps IPv6 Flowing
    [Documentation]    The same sweep for the other family: the IPv4 arm
    ...    is released, the session narrows to its IPv6 arms (not ended),
    ...    which stay on the UP, and the client's renewal and then its
    ...    DISCOVER are dropped by name.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/ipv4-off.json
    Wait For Log Line    ${cp}    "msg":"family ended by the profile"    10s    "ac":"ac-dual","profile":"dual","ipv4":false,"ipv6":true,"session_ended":false
    Wait Until Keyword Succeeds    30s    1s
    ...    IPv4 Sessions In VPP Should Be Exactly    ${up1}    1
    IPv6 Sessions In VPP Should Be    ${up1}    2
    ${drops} =    Count Log Lines    ${cp}    ${v4-drop}
    Wait For New Log Line    ${cp}    ${v4-drop}    ${drops}    90s
    Log Line Present    ${cp}    ${v4-drop}    "ac":"ac-dual"

Setting IPv4 Again Serves The Next DISCOVER On The Live Session
    [Documentation]    bngblaster's DHCPv4 client restarts at its lease
    ...    expiry (60 s), so its DISCOVER arrives within two minutes; the
    ...    installed session takes the IPv4 arm back with no second
    ...    admission and no new session, and the IPv4 downstream moves.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/ipv4-on.json
    Wait Until Keyword Succeeds    120s    2s
    ...    IPv4 Sessions In VPP Should Be Exactly    ${up1}    2
    IPv6 Sessions In VPP Should Be    ${up1}    2
    ${rx0} =    Session Traffic Field    ${subscribers}    1    downstream-ipv4-rx-packets
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Traffic Field Exceeds    ${subscribers}    1    downstream-ipv4-rx-packets    ${rx0}
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    3    a family toggle created a new session instead of joining the live one

A Profile Serving A Family Its Circuit Does Not Punt Is Refused At The Commit
    [Documentation]    osvbng:validate ipoe-punt (ADR 0019): enabling IPv6
    ...    on the profile of a circuit whose punt-protocol lists DHCPV4
    ...    alone would serve a family the UP never delivers; the commit
    ...    is refused with the circuit and the profile named, and the
    ...    running configuration is untouched.
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/punt-refused.json
    Should Not Be Equal As Integers    ${rc}    0    the commit was accepted: ${out}
    Should Contain    ${out}    ipoe profile v4-strict serves ipv6 but punt-protocol lists no DHCPV6
    IPv4 Sessions In VPP Should Be Exactly    ${up1}    2
    IPv6 Sessions In VPP Should Be    ${up1}    2

Every Flow Was Verified
    [Documentation]    Blaster verified every flow of every session
    ...    before the toggles (the counter is cumulative); the dual
    ...    session's IPv4 downstream moves at the end.
    Verify Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows-per-session}
    Stop BNG Blaster    ${subscribers}

*** Keywords ***
Deploy Family Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Family Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    17-ipoe-families    ${cover-nodes}

IPv4 Sessions In VPP Should Be Exactly
    [Arguments]    ${up}    ${expected}
    ${n} =    Sessions In VPP    ${up}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} IPv4 sessions, want ${expected}
