# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
RADIUS attribute maps (ADR 0123 and 0124, osvbng #833 and #834;
research/radius-attribute-maps.md, design/radius-attribute-maps.md)
on a two-UP group. The shipped Cisco and Juniper files are imported
with the CLI exactly as docs/config/aaa.md tells an operator to, the
operator adds one rule of their own to the cisco map, and the RADIUS
group selects it. FreeRADIUS then answers in Cisco-AVPairs only.

Five IPoE subscribers on one N:1 circuit: DEV-1 comes online with
the mapped pool, primary DNS server and service profile on both
members; DEV-2 with the ISG form of the pool and its native
MS-Primary-DNS-Server over the mapped one (native wins); DEV-3's
mapped pool is one the configuration lacks and the session is refused
by name; DEV-4's vrf-id and the VRF's pool put it in the biz VRF with
the policers its sub-qos-policy-in and -out name; DEV-5's vrf-id names
an instance its profile's pool is not in, and it is refused. The
Access-Request and the accounting records carry the mapped
circuit-id-tag and remote-id-tag beside the native DSL Forum pair,
and each rule's counters say what it did. A CoA in a Cisco-AVPair
changes the profile and the policer through the map on both members,
matched by vrf-id beside the address, and an AVPair no rule matches
is NAKed 401. With the group active on up2 and back on up1 the mapped
values hold and a CoA through the map lands on both members (rule
10).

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

Suite Setup         Deploy Maps Lab
Suite Teardown      Destroy Maps Lab

*** Variables ***
${lab-name}         osvbng-radius-attribute-maps
${lab-file}         ${CURDIR}/79-radius-attribute-maps.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-am
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${das}              172.31.100.10:3799
${coa-secret}       coasecret
${pool}             10.1.2
${biz-pool}         10.9.0
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${radius}           /subscriber-management/aaa/radius
${rules}            /subscriber-management/aaa/radius/attribute-maps/attribute-map[name=cisco]/rules/rule

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Log Line    ${cp}    "msg":"radius dynamic authorization server listening"    30s    "listen":"${das}"

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

# --- The import ---

The Shipped Cisco And Juniper Files Import With The CLI
    [Documentation]    RAM-14, ADR 0123 point 8: each file merges at
    ...    aaa/radius with `osvbng set` and one commit, as the docs say;
    ...    the operator's own rule joins the cisco map, the group selects
    ...    it, and the definitions read back from the tree.
    ${cisco} =    Get File    ${CURDIR}/../../docs/config/radius/cisco.json
    ${juniper} =    Get File    ${CURDIR}/../../docs/config/radius/juniper.json
    Run CLI    ${cp}    configure
    Run CLI    ${cp}    set    ${radius}    ${cisco}
    Run CLI    ${cp}    set    ${radius}    ${juniper}
    Run CLI    ${cp}    set    ${rules}\[id=300]
    ...    {"config": {"id": 300, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "subscriber:service-profile=", "target": "SERVICE_PROFILE"}}
    Run CLI    ${cp}    set    ${radius}/server-groups/server-group[name=g1]/config/attribute-map    cisco
    ${out} =    Run CLI    ${cp}    commit    -m    cisco attribute map
    Should Start With    ${out}    committed generation
    Wait Until Keyword Succeeds    10s    1s
    ...    State Leaf Should Be    ${cp}    ${radius}/dictionary/attribute[name=Cisco-AVPair]/state/vendor-id    9
    State Leaf Should Be    ${cp}    ${radius}/dictionary/attribute[name=ERX-Primary-Dns]/state/vendor-id    4874

# --- The Accept ---

Two Cisco Subscribers Come Online With The Mapped Pool On Both Members
    [Documentation]    RAM-2 (rfc2865 5.26): addr-pool= and ip:addr-pool=
    ...    are Framed-Pool to the reader, so both sessions draw from
    ...    radius-pool, the address on the active member and the backup.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    3
    Wait For Sessions In VPP    ${up1}    2    prefix=${pool}
    Wait For Sessions In VPP    ${up2}    2    prefix=${pool}
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    3
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    3
    ${dev1} =    Evaluate    next(s for s in $sessions if s['user'] == 'DEV-1')
    ${dev2} =    Evaluate    next(s for s in $sessions if s['user'] == 'DEV-2')
    ${dev4} =    Evaluate    next(s for s in $sessions if s['user'] == 'DEV-4')
    Should Start With    ${dev1}[ip]    ${pool}.
    Should Start With    ${dev2}[ip]    ${pool}.
    Should Start With    ${dev4}[ip]    ${biz-pool}.
    Set Suite Variable    ${DEV1}    ${dev1}
    Set Suite Variable    ${DEV2}    ${dev2}
    Set Suite Variable    ${DEV4}    ${dev4}

The Mapped Service Profile Reaches Both Members
    [Documentation]    RAM-2: the operator's subscriber:service-profile=
    ...    rule is Veesix-Service-Profile to the reader; gold's clamp is on
    ...    DEV-1 on both members and basic's on DEV-2.
    IPoE Session Clamp Should Be    ${up1}    ${DEV1}[ip]    1300    1280
    IPoE Session Clamp Should Be    ${up2}    ${DEV1}[ip]    1300    1280
    Subscriber Leaf Should Be    ${cp}    ${DEV1}[id]    service-profile    gold
    Subscriber Leaf Should Be    ${cp}    ${DEV2}[id]    service-profile    basic

The Mapped DNS Server Is Offered And The Native One Wins
    [Documentation]    RAM-2, RAM-5 (ADR 0123 point 4): primary-dns= is
    ...    MS-Primary-DNS-Server to the reader, so DEV-1's DHCP offer
    ...    carries 192.0.2.53 over the pool's 9.9.9.9; DEV-2's Accept
    ...    carries the native attribute as well, which wins.
    ${dns} =    Session Info Field    ${subscribers}    1    ipv4-dns1
    Should Be Equal    ${dns}    192.0.2.53
    ${dns} =    Session Info Field    ${subscribers}    2    ipv4-dns1
    Should Be Equal    ${dns}    198.51.100.1

A Mapped Pool The Configuration Lacks Refuses The Session By Name
    [Documentation]    RAM-4 (rfc2869 5.18, rule 8a): DEV-3's addr-pool=
    ...    names no pool, and the Accept is a reject by Framed-Pool's name
    ...    as a native attribute's would be; DEV-3 is in no member.
    Wait For Log Line    ${cp}    "msg":"radius accept treated as a reject"    30s    names no configured pool
    Log Line Present    ${cp}    "msg":"radius accept treated as a reject"    Framed-Pool \\"nowhere\\"
    Sessions In VPP Exactly    ${up1}    2
    Sessions In VPP Exactly    ${up2}    2

The Mapped VRF And Policers Reach Both Members
    [Documentation]    RAM-15, RAM-17, RAM-20 (ADR 0124 points 2, 4 and
    ...    5): vrf-id= is Veesix-Network-Instance and the VRF's pool is in
    ...    it, so DEV-4 is admitted and routed in biz on both members;
    ...    sub-qos-policy-in= and -out= are the upstream and downstream
    ...    policers by name, over the basic profile's none, on both.
    Wait For Sessions In VPP    ${up1}    1    prefix=${biz-pool}    vrf=biz
    Wait For Sessions In VPP    ${up2}    1    prefix=${biz-pool}    vrf=biz
    FOR    ${up}    IN    ${up1}    ${up2}
        IPoE Session Policer Should Be    ${up}    ${DEV4}[ip]    up    2r3c    1000
        IPoE Session Policer Should Be    ${up}    ${DEV4}[ip]    down    2r3c    2000
    END

A VRF The Session's Pool Is Not In Refuses The Session By Name
    [Documentation]    RAM-15 (ADR 0124 point 2, rule 8a): DEV-5's vrf-id
    ...    names biz and its profile's pool is in the default instance;
    ...    the instance is a check on the pool, never a selection, so the
    ...    session is refused with the pool and its instance named.
    Wait For Log Line    ${cp}    "msg":"admission refused, network instance"    30s    ipv4 pool homes is in the default instance
    ${n} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    network-instance-refused
    Should Be True    ${n} >= 1

# --- The requests ---

The Access-Request Carries The Mapped AVPairs Beside The DSL Forum Pair
    [Documentation]    RAM-7 (rfc2865 5.44): the request rules add
    ...    circuit-id-tag and remote-id-tag from the option 82 pair, and
    ...    the native Agent-Circuit-Id and Agent-Remote-Id are still sent.
    Log Line Present    ${freeradius}    Cisco-AVPair = "circuit-id-tag=eth 0/1/1:100.7"
    Log Line Present    ${freeradius}    Cisco-AVPair = "remote-id-tag=DEV-1"
    Log Line Present    ${freeradius}    ADSL-Agent-Remote-Id = 0x4445562d31

The Accounting Records Carry The Mapped AVPairs
    [Documentation]    RAM-7 (rfc2866 5.13): every Start carries the
    ...    accounting rules' AVPairs over the session's own option 82.
    ${got} =    Radius Detail Last For    ${freeradius}    ${DEV1}[acct]    Start    Cisco-AVPair
    Should Be Equal    ${got}    "remote-id-tag=DEV-1"
    ${n} =    Radius Detail Count    ${freeradius}    Cisco-AVPair = "circuit-id-tag=eth 0/1/2:100.7"
    Should Be True    ${n} >= 1    no record of DEV-2 carried its circuit-id-tag

Each Rule Counts What It Matched
    [Documentation]    RAM-12 (ADR 0123 point 7): the pool rules matched
    ...    once each, the DNS rule matched DEV-1's and was shadowed by
    ...    DEV-2's native attribute, the request rules matched, and a rule
    ...    nothing sent reads zero.
    FOR    ${id}    ${leaf}    ${want}    IN
    ...    10    matched    2
    ...    11    matched    1
    ...    20    matched    1
    ...    20    shadowed    1
    ...    300    matched    1
    ...    100    matched    3
    ...    40    matched    2
    ...    50    matched    1
    ...    51    matched    1
    ...    31    matched    0
        ${n} =    Counter Of    ${cp}    ${rules}\[id=${id}]/state/counters    ${leaf}
        Should Be True    ${n} >= ${want} if ${want} else ${n} == 0    rule ${id} ${leaf} is ${n}, want ${want}
    END

# --- CoA ---

A CoA Through The Map Changes The Profile On Both Members
    [Documentation]    RAM-6 (rfc5176 3.5, 3.6; ADR 0123 point 5): the
    ...    client's group's map turns the AVPair into
    ...    Veesix-Service-Profile, the CoA is ACKed and basic's clamp is on
    ...    DEV-1 on both members.
    ${out} =    Radclient    coa    Acct-Session-Id = "${DEV1}[acct]"\nCisco-AVPair = "subscriber:service-profile=basic"
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${DEV1}[ip]    1460    1440
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${DEV1}[ip]    1460    1440
    Subscriber Leaf Should Be    ${cp}    ${DEV1}[id]    service-profile    basic

An AVPair No Rule Matches Is NAKed 401
    [Documentation]    RAM-6 (rfc5176 3.6): an AVPair the map does not
    ...    translate is still an attribute the CoA table does not support.
    ${out} =    Radclient    coa    Acct-Session-Id = "${DEV1}[acct]"\nCisco-AVPair = "ip:ipv4-mtu=1480"
    Should Contain    ${out}    Received CoA-NAK
    Should Contain    ${out}    Error-Cause = Unsupported-Attribute
    IPoE Session Clamp Should Be    ${up1}    ${DEV1}[ip]    1460    1440

A CoA Matched By vrf-id And The Address Changes The Policer On Both Members
    [Documentation]    RAM-16, RAM-19 (ADR 0124 points 3 and 4; Cisco's
    ...    vrf-id beside Framed-IP-Address as the session key): the map
    ...    turns vrf-id into Veesix-Network-Instance, which identifies, and
    ...    sub-qos-policy-out into the downstream policer, which changes;
    ...    a vrf-id naming no instance matches no session and is NAKed 503.
    ${out} =    Radclient    coa    Framed-IP-Address = ${DEV4}[ip]\nCisco-AVPair = "vrf-id=biz"\nCisco-AVPair += "sub-qos-policy-out=up-1m"
    Should Contain    ${out}    Received CoA-ACK
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    10s    1s    IPoE Session Policer Should Be    ${up}    ${DEV4}[ip]    down    2r3c    1000
    END
    ${out} =    Radclient    coa    Framed-IP-Address = ${DEV4}[ip]\nCisco-AVPair = "vrf-id=nowhere"\nCisco-AVPair += "sub-qos-policy-out=down-2m"
    Should Contain    ${out}    Received CoA-NAK
    Should Contain    ${out}    Error-Cause = Session-Context-Not-Found
    IPoE Session Policer Should Be    ${up1}    ${DEV4}[ip]    down    2r3c    1000

# --- Resilience (rule 10) ---

The Mapped Values Hold Across A Switchover To up2
    [Documentation]    RAM-13 (rule 10, TR-459 4.4): with the group
    ...    Backup on up1 and Active on up2 both sessions keep their mapped
    ...    addresses on both members, and a CoA through the map lands on
    ...    both.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Sessions In VPP Exactly    ${up1}    2
    Sessions In VPP Exactly    ${up2}    2
    Session Should Be Live    ${DEV2}
    ${out} =    Radclient    coa    Acct-Session-Id = "${DEV1}[acct]"\nCisco-AVPair = "subscriber:service-profile=gold"
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${DEV1}[ip]    1300    1280
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${DEV1}[ip]    1300    1280
    # DEV-4 keeps its VRF and the policers the map and the CoA named.
    FOR    ${up}    IN    ${up1}    ${up2}
        Sessions In VPP Should Be    ${up}    1    prefix=${biz-pool}    vrf=biz
        IPoE Session Policer Should Be    ${up}    ${DEV4}[ip]    up    2r3c    1000
        IPoE Session Policer Should Be    ${up}    ${DEV4}[ip]    down    2r3c    1000
    END

The Mapped Values Hold Across A Switchover Back To up1
    [Documentation]    RAM-13: back on up1, the same: both sessions on
    ...    both members, DEV-1's gold from the CoA kept on the new active.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Sessions In VPP Exactly    ${up1}    2
    Sessions In VPP Exactly    ${up2}    2
    IPoE Session Clamp Should Be    ${up1}    ${DEV1}[ip]    1300    1280
    Session Should Be Live    ${DEV1}
    Session Should Be Live    ${DEV2}
    Session Should Be Live    ${DEV4}
    IPoE Session Policer Should Be    ${up1}    ${DEV4}[ip]    down    2r3c    1000

*** Keywords ***
Deploy Maps Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Maps Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    79-radius-attribute-maps    ${cover-nodes}

Session Should Be Live
    [Arguments]    ${s}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Should Contain    ${ids}    ${s}[id]    ${s}[id] ended
    ${out} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    Should Contain    ${out}    ${s}[ip]${SPACE}    ${s}[ip] is gone from up1
    ${out} =    Execute VPP Command    ${up2}    show bng_ipoe sessions
    Should Contain    ${out}    ${s}[ip]${SPACE}    ${s}[ip] is gone from up2

Sessions In VPP Exactly
    [Arguments]    ${up}    ${expected}
    ${n} =    Sessions In VPP    ${up}    ${pool}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} sessions
