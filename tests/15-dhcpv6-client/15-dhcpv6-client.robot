# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The DHCPv6 server rules bngblaster cannot shape, sent by the scripted
client (lib/dhcp6-client.py) on the 01 topology, one case per rule
(design/dhcpv6-ipoe.md, "tests/15-dhcpv6-client"): the RA before any
Solicit, Rapid Commit on and off, Confirm's three answers, a Rebind
that recreates a lost lease in place, Decline, Information-request,
a second IAID from the same DUID, a foreign Server Identifier, a
unicast Solicit, a PD-only and a v6-only subscriber, exhaustion
inside the IA and a Renew with no binding. Every assertion is the
reply rfc9915 18.3 says the server MUST send or MUST NOT send, plus
the CP's own log of why. The circuits: ac-1 (100/7) dual stack with
both pools, ac-pd (101) PD only, ac-v6 (102) v6 only over the dual
pools, ac-tiny (103) a /126 pool with three usable addresses. The
policy is ACCEPT_ALL over the MAC, so admission never refuses here.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../dhcpclient.robot
Resource            ../dhcp6client.robot
Resource            ../ndclient.robot

Suite Setup         Deploy Client Lab
Suite Teardown      Destroy Client Lab

*** Variables ***
${lab-name}         osvbng-ipoe-punt
${lab-file}         ${CURDIR}/../01-ipoe-punt/01-ipoe-punt.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${dual}             eth1.100.7
${pd-only}          eth1.101
${v6-only}          eth1.102
${tiny}             eth1.103
${virtual-mac}      02:00:5e:00:01:01
${gateway6}         2001:db8:1::1
${gateway6-ll}      fe80::5eff:fe00:101
# A: the client that holds a session for most of the suite; B, C, D
# and E are the clients the server has no record of when they speak.
${mac-a}            02:00:00:00:15:01
${mac-b}            02:00:00:00:15:02
${mac-c}            02:00:00:00:15:03
${mac-d}            02:00:00:00:15:04
${mac-e}            02:00:00:00:15:05
# DUID-EN with PEN 3561 and "foo": nobody's server here (rfc9915 11.3).
${foreign-duid}     000200000de9666f6f

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

The RA Before Any Solicit Carries M And O
    [Documentation]    rfc4861 4.2, ADR 0041 point 3 (DH6-240): the
    ...    circuit's RA answers a Router Solicitation before any DHCPv6
    ...    exchange, M and O set so the host goes to DHCPv6 for its
    ...    address and its other configuration.
    ${ra} =    Client Router Solicitation    ${subscribers}    ${v6-only}    ${mac-e}
    Reply Should Be An RA    ${ra}    ${virtual-mac}

A Storm Of Solicitations From Distinct C-VLANs Of One S-VLAN Is Answered Within A Second Each
    [Documentation]    ADR 0089 (DH6-467, DH6-472; vbng #599): 300
    ...    subscribers of the circuit that matches any inner tag of
    ...    S-VLAN 200 solicit at once, each on its own C-VLAN from its
    ...    own MAC, as after an access node's restart. Every one is
    ...    answered by its own RA at its own MAC inside
    ...    MAX_RA_DELAY_TIME plus the rig's slack, with M set, and none
    ...    by a multicast: no limit of the answer is the circuit's.
    ${out} =    ND Client    ${subscribers}    eth1    02:00:00:15:20:00    rs-storm
    ...    --count 300 --inner-first 1    pre=--vlan 200 --timeout 3
    Should Be Equal As Integers    ${out}[answered]    300    answered ${out}[answered] of 300, missing ${out}[missing]
    Should Be True    ${out}[max_delay] < 1.0    the slowest answer took ${out}[max_delay] s
    Should Be Equal As Integers    ${out}[to_all_nodes]    0
    Should Be Equal As Integers    ${out}[multicast_mac_ras]    0

A Solicitation From The Unspecified Address Is Answered To All-Nodes At The Solicitor's MAC
    [Documentation]    rfc4861 6.2.6 with rfc6085 (DH6-468; ADR 0089
    ...    point 2): a solicitor with no address yet is answered at
    ...    all-nodes, here at its own MAC and tags, so on a circuit that
    ...    cannot send one multicast for every C-VLAN it is still
    ...    answered, and nobody else's answer waits for it. Twenty at
    ...    once on C-VLANs the storm did not use.
    ${out} =    ND Client    ${subscribers}    eth1    02:00:00:15:30:00    rs-storm
    ...    --count 20 --inner-first 1001 --unspecified    pre=--vlan 200 --timeout 3
    Should Be Equal As Integers    ${out}[answered]    20    answered ${out}[answered] of 20, missing ${out}[missing]
    Should Be Equal As Integers    ${out}[to_all_nodes]    20
    Should Be Equal As Integers    ${out}[multicast_mac_ras]    0

A Subscriber's Second Solicitation Inside The Interval Spends Only Its Own Budget
    [Documentation]    ADR 0089 points 1 and 3 (DH6-472): on the
    ...    inner-any circuit the line is the subscriber whatever MAC it
    ...    sends from. C-VLAN 1 solicited in the storm above and again
    ...    here from another MAC within 3.5 s of nothing: the first of
    ...    two at once is answered and the second, the same line, is
    ...    dropped as over its limit, while a neighbour line asked in
    ...    the same breath is answered.
    Sleep    4s    the lines of the storm are past their interval
    ${limited} =    VPP Node Error Count    ${cp}    up-lab-1    bng-srg-nd    RS over its subscriber's intake limit, dropped
    ${first} =    ND Client    ${subscribers}    eth1    02:00:00:15:40:01    rs    pre=--vlan 200.1
    Reply Should Be An RA    ${first}[reply]    ${virtual-mac}
    ${second} =    ND Client    ${subscribers}    eth1    02:00:00:15:40:02    rs    pre=--vlan 200.1 --timeout 1.5
    Should Be Equal    ${second}[reply]    ${None}    the same line was answered twice inside its interval
    ${neighbour} =    ND Client    ${subscribers}    eth1    02:00:00:15:40:03    rs    pre=--vlan 200.2
    Reply Should Be An RA    ${neighbour}[reply]    ${virtual-mac}
    ${now} =    VPP Node Error Count    ${cp}    up-lab-1    bng-srg-nd    RS over its subscriber's intake limit, dropped
    ${dropped} =    Evaluate    ${now} - ${limited}
    Should Be Equal As Integers    ${dropped}    1

Rapid Commit On Takes The Two-Message Exchange
    [Documentation]    rfc9915 18.3.1 (DH6-47, DH6-96, DH6-97): a
    ...    Solicit with Rapid Commit is answered by a Reply with the
    ...    Rapid Commit option, the IA_NA address and the IA_PD prefix
    ...    with the profile's lifetimes and T1 and T2 (ADR 0040 point
    ...    6), and the session installs on the UP with both.
    ${reply} =    Client Rapid Exchange    ${subscribers}    ${dual}    ${mac-a}
    ${address} =    IA NA Address    ${reply}
    ${prefix} =    IA PD Prefix    ${reply}
    Should Start With    ${address}    2001:db8:2:    IA_NA address ${address}
    Should Start With    ${prefix}    2001:db8:100:    delegated prefix ${prefix}
    Should End With    ${prefix}    /56    delegated prefix ${prefix}
    Should Be Equal As Integers    ${reply}[ia_na][0][addresses][0][preferred]    300
    Should Be Equal As Integers    ${reply}[ia_na][0][addresses][0][valid]    600
    Should Be Equal As Integers    ${reply}[ia_na][0][t1]    150
    Should Be Equal As Integers    ${reply}[ia_na][0][t2]    240
    Should Be Equal    ${reply}[dns]    ${{["2001:db8::53"]}}
    Set Suite Variable    ${server}    ${reply}[server_id]
    Set Suite Variable    ${address}
    Set Suite Variable    ${prefix}
    Wait For IPv6 Sessions In VPP    ${up1}    1

A Subscriber's Unsolicited NA Is Counted And Dropped Without A Punt
    [Documentation]    rfc9131 6.1.2, ADR 0041 point 7 (DH6-231,
    ...    DH6-233): a subscriber that configured its IA_NA address
    ...    sends up to MAX_NEIGHBOR_ADVERTISEMENT unsolicited NAs for it
    ...    to all-routers, one per RetransTimer; the UP's ND node counts
    ...    and drops them, nothing reaches the CP, and the session and
    ...    its forwarding are untouched (the address is the session's,
    ...    so the anti-spoof filter passes the NA to the node).
    ${dropped} =    VPP Node Error Count    ${cp}    up-lab-1    bng-srg-nd    NA from the subscriber side, dropped
    ${punts} =    Punts Through    ${cp}    up-lab-1
    Client Announces Its Address    ${subscribers}    ${dual}    ${mac-a}    ${address}
    Wait Until Keyword Succeeds    10s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-srg-nd    NA from the subscriber side, dropped    ${dropped + 2}
    Sleep    1s
    ${now} =    Punts Through    ${cp}    up-lab-1
    Should Be Equal As Integers    ${now}    ${punts}    an NA from the subscriber was punted to the CP
    IPv6 Sessions In VPP Should Be    ${up1}    1

A Confirm Is Answered Success, NotOnLink Or Not At All
    [Documentation]    rfc9915 18.3.3 (DH6-107, DH6-108): the bound
    ...    address is on the link, Success; an address from another
    ...    prefix, NotOnLink; a Confirm with only a prefix carries
    ...    nothing the server can test and MUST NOT be answered.
    ${reply} =    Client Confirm    ${subscribers}    ${dual}    ${mac-a}    --na-addr ${address} --no-pd
    Reply6 Should Be    ${reply}    reply
    Top Status Should Be    ${reply}    Success
    ${reply} =    Client Confirm    ${subscribers}    ${dual}    ${mac-a}    --na-addr 2001:db8:9::1 --no-pd
    Reply6 Should Be    ${reply}    reply
    Top Status Should Be    ${reply}    NotOnLink
    ${drops} =    Count Log Lines    ${cp}    confirm with no addresses
    ${reply} =    Client Confirm    ${subscribers}    ${dual}    ${mac-a}    --no-na --pd-prefix ${prefix}
    Reply6 Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    confirm with no addresses    ${drops}    5s

A Second IAID From The Same DUID Takes The Binding Over
    [Documentation]    DH6-14: the binding is the subscriber key's, one
    ...    IA_NA per key (ADR 0040 point 7); a Solicit naming a new
    ...    IAID is answered with the same address under the new IAID,
    ...    and nothing else is allocated.
    ${reply} =    Client Rapid Exchange    ${subscribers}    ${dual}    ${mac-a}    --iaid-na 7
    Should Be Equal    ${reply}[ia_na][0][iaid]    ${7}
    ${again} =    IA NA Address    ${reply}
    Should Be Equal    ${again}    ${address}    a second IAID drew a second address
    IPv6 Sessions In VPP Should Be    ${up1}    1

A Foreign Server Identifier Is Dropped
    [Documentation]    rfc9915 16.4, 16.6 (DH6-8, DH6-21, DH6-35): a
    ...    Request or Renew whose Server Identifier is not ours is
    ...    discarded, counted and never answered.
    ${drops} =    Count Log Lines    ${cp}    foreign server identifier
    ${reply} =    Client Request    ${subscribers}    ${dual}    ${mac-a}    ${foreign-duid}    --na-addr ${address}
    Reply6 Should Be Silence    ${reply}
    ${reply} =    Client Renew    ${subscribers}    ${dual}    ${mac-a}    ${foreign-duid}    --na-addr ${address}
    Reply6 Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    foreign server identifier    ${drops}    5s
    ${after} =    Count Log Lines    ${cp}    foreign server identifier
    ${want} =    Evaluate    ${drops} + 2
    Should Be Equal As Integers    ${after}    ${want}

A Unicast Solicit Is Dropped
    [Documentation]    rfc9915 16 and 18.4 (DH6-222): a client message
    ...    sent to the server's unicast address without a Server
    ...    Unicast option in force is discarded and counted; the
    ...    server never sends Server Unicast (ADR 0040 point 9). To the
    ...    gateway's global address the UP drops it first, a link-local
    ...    source never leaving the link (rfc4291 2.5.6, ADR 0042
    ...    point 3); to the gateway's link-local it is punted and the
    ...    CP's validation drops it (rfc9915 16).
    ${drops} =    Count Log Lines    ${cp}    unicast client message
    ${off0} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input6    off_link
    ${reply} =    Client Solicit    ${subscribers}    ${dual}    ${mac-b}    --rapid-commit --unicast ${gateway6}
    Reply6 Should Be Silence    ${reply}
    Wait Until Keyword Succeeds    5s    0.5s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-ipoe-input6    off_link    ${off0}
    ${seen} =    Count Log Lines    ${cp}    unicast client message
    Should Be Equal As Integers    ${seen}    ${drops}    the unicast Solicit to the global gateway reached the CP
    ${reply} =    Client Solicit    ${subscribers}    ${dual}    ${mac-b}    --rapid-commit --unicast ${gateway6-ll}
    Reply6 Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    unicast client message    ${drops}    5s

A Renew For A Key With No Binding Gets NoBinding
    [Documentation]    rfc9915 18.3.4 (DH6-111): a Renew naming an IA
    ...    the server holds no binding for is answered with NoBinding
    ...    inside that IA, nothing assigned, no session installed.
    ${reply} =    Client Renew    ${subscribers}    ${dual}    ${mac-b}    ${server}    --na-addr 2001:db8:2::99 --pd-prefix 2001:db8:100:9900::/56
    Reply6 Should Be    ${reply}    reply
    IA NA Status Should Be    ${reply}    NoBinding
    IA PD Status Should Be    ${reply}    NoBinding
    IPv6 Sessions In VPP Should Be    ${up1}    1

A Rebind After The Lease Was Lost Returns In Place
    [Documentation]    rfc9915 18.3.5 (DH6-114 to DH6-118): a Rebind
    ...    for an address and a prefix the server holds no record of
    ...    (the CP lost the lease, the client did not) is answered
    ...    with the same address and prefix when they are on the link
    ...    and free, and the session installs; an address off the
    ...    link is returned with lifetimes 0.
    ${reply} =    Client Rebind    ${subscribers}    ${dual}    ${mac-c}    --na-addr 2001:db8:2::77 --pd-prefix 2001:db8:100:7700::/56
    Reply6 Should Be    ${reply}    reply
    ${got} =    IA NA Address    ${reply}
    Should Be Equal    ${got}    2001:db8:2::77    the Rebind did not return the address in place
    ${pd} =    IA PD Prefix    ${reply}
    Should Be Equal    ${pd}    2001:db8:100:7700::/56    the Rebind did not return the prefix in place
    Wait For IPv6 Sessions In VPP    ${up1}    2
    ${reply} =    Client Rebind    ${subscribers}    ${dual}    ${mac-d}    --na-addr 2001:db8:9::77 --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal As Integers    ${reply}[ia_na][0][addresses][0][valid]    0
    IPv6 Sessions In VPP Should Be    ${up1}    2

An Information-request Is Answered With The DNS Options
    [Documentation]    rfc9915 18.3.6, rfc3646, rfc8415 21.23 (DH6-7,
    ...    DH6-177 to DH6-179): the DNS Recursive Name Server list, the
    ...    Domain Search List and the Information Refresh Time, no IA,
    ...    nothing assigned, with or without a Client Identifier.
    ${reply} =    Client Information Request    ${subscribers}    ${dual}    ${mac-d}
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[dns]    ${{["2001:db8::53"]}}
    Should Be Equal    ${reply}[domain_list]    ${{["lab.example"]}}
    Should Be True    ${reply}.get("info_refresh", 0) >= 600    no Information Refresh Time: ${reply}
    Should Not Contain    ${reply}    ia_na
    ${reply} =    Client Information Request    ${subscribers}    ${dual}    ${mac-d}    --anonymous
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[dns]    ${{["2001:db8::53"]}}
    IPv6 Sessions In VPP Should Be    ${up1}    2

A PD-Only Subscriber Gets NoAddrsAvail In Its IA_NA
    [Documentation]    rfc9915 18.3.1, 21.13 (DH6-128, DH6-129): the
    ...    subscriber profile holds a pd-pool and no ipv6-pool, so the
    ...    IA_PD is delegated and the IA_NA carries NoAddrsAvail inside
    ...    the IA, the Reply is still sent and the session installs
    ...    with the prefix alone.
    ${reply} =    Client Rapid Exchange    ${subscribers}    ${pd-only}    ${mac-a}
    ${pd} =    IA PD Prefix    ${reply}
    Should Start With    ${pd}    2001:db8:100:    delegated prefix ${pd}
    IA NA Status Should Be    ${reply}    NoAddrsAvail
    Wait Until Keyword Succeeds    45s    1s
    ...    PD-Only Session Should Be In VPP    ${up1}    ${mac-a}    ${pd}
    IPv6 Sessions In VPP Should Be    ${up1}    2

A V6-Only Subscriber Is Served IPv6 And Dropped For IPv4
    [Documentation]    ADR 0040 point 3 (the family drop): the ipoe
    ...    profile enables IPv6 alone, so the Solicit is served from
    ...    both pools and the DISCOVER on the same circuit, punted
    ...    because the circuit lists DHCPV4 too, is dropped and counted
    ...    by family, never NAKed.
    ${reply} =    Client Rapid Exchange    ${subscribers}    ${v6-only}    ${mac-b}
    IA NA Address    ${reply}
    IA PD Prefix    ${reply}
    Wait For IPv6 Sessions In VPP    ${up1}    3
    ${drops} =    Count Log Lines    ${cp}    "msg":"dhcpv4 message dropped, profile serves no ipv4"
    ${offer} =    Client Discover    ${subscribers}    ${v6-only}    ${mac-b}
    dhcpclient.Reply Should Be Silence    ${offer}
    Wait For New Log Line    ${cp}    "msg":"dhcpv4 message dropped, profile serves no ipv4"    ${drops}    5s

NoAddrsAvail Inside The IA On Exhaustion
    [Documentation]    rfc9915 18.3.1, 18.3.2 (DH6-100 to DH6-103,
    ...    DH6-129): the /126 pool holds three usable addresses (the
    ...    subnet-router anycast is reserved, rfc4291 2.6.1); the
    ...    fourth client's Solicit is answered with an Advertise whose
    ...    IA_NA carries NoAddrsAvail, no Reply and no session.
    FOR    ${n}    IN RANGE    1    4
        ${reply} =    Client Rapid Exchange    ${subscribers}    ${tiny}    02:00:00:00:16:0${n}    --no-pd
        ${got} =    IA NA Address    ${reply}
        Should Start With    ${got}    2001:db8:3::    address ${got} from the tiny pool
    END
    Wait For IPv6 Sessions In VPP    ${up1}    3    prefix=2001:db8:3    pd=${False}
    ${reply} =    Client Solicit    ${subscribers}    ${tiny}    02:00:00:00:16:09    --rapid-commit --no-pd
    Reply6 Should Be    ${reply}    advertise
    IA NA Status Should Be    ${reply}    NoAddrsAvail
    IPv6 Sessions In VPP Should Be    ${up1}    3    prefix=2001:db8:3    pd=${False}

A Declined Address Is Withheld
    [Documentation]    rfc9915 18.3.8 (DH6-123, DH6-124): the client
    ...    found its address in use; the server frees the IA_NA arm,
    ...    answers Success, logs loudly and withholds the address, so
    ...    the next Solicit draws another one and the session keeps
    ...    its prefix throughout.
    ${reply} =    dhcp6client.Client Decline    ${subscribers}    ${dual}    ${mac-a}    ${server}    --na-addr ${address} --no-pd
    Reply6 Should Be    ${reply}    reply
    Top Status Should Be    ${reply}    Success
    Wait For Log Line    ${cp}    ipv6 address declined by subscriber, withheld    5s
    ${reply} =    Client Rapid Exchange    ${subscribers}    ${dual}    ${mac-a}
    ${fresh} =    IA NA Address    ${reply}
    Should Not Be Equal    ${fresh}    ${address}    the declined address was assigned again
    ${pd} =    IA PD Prefix    ${reply}
    Should Be Equal    ${pd}    ${prefix}    the prefix changed across the decline
    Set Suite Variable    ${address}    ${fresh}
    # The Reply leaves once the record is journaled; the UP programs
    # the re-asserted entity after it (ADR 0033 point 4), so this
    # waits rather than reads once.
    Wait For IPv6 Sessions In VPP    ${up1}    3    10s

Rapid Commit Off Takes The Advertise And Request Path
    [Documentation]    rfc9915 18.3.1, 18.3.2 (DH6-54, DH6-98, DH6-162):
    ...    with the profile's rapid-commit cleared over gNMI, a Solicit
    ...    carrying Rapid Commit is answered by an Advertise with
    ...    Preference 255 (ADR 0040 point 5) and no Rapid Commit, the
    ...    Request naming our Server Identifier and the advertised IAs
    ...    draws the Reply, and the live sessions are untouched by the
    ...    commit.
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/no-rapid-commit.json
    Wait For New Audit Clean    ${cp}    ${audits}
    IPv6 Sessions In VPP Should Be    ${up1}    3
    ${adv} =    Client Solicit    ${subscribers}    ${dual}    ${mac-e}    --rapid-commit
    Reply6 Should Be    ${adv}    advertise
    Should Be Equal As Integers    ${adv}[preference]    255
    Should Not Contain    ${adv}    rapid_commit
    ${offered} =    IA NA Address    ${adv}
    ${offered-pd} =    IA PD Prefix    ${adv}
    IPv6 Sessions In VPP Should Be    ${up1}    3
    ${reply} =    Client Request    ${subscribers}    ${dual}    ${mac-e}    ${adv}[server_id]    --na-addr ${offered} --pd-prefix ${offered-pd}
    Reply6 Should Be    ${reply}    reply
    ${got} =    IA NA Address    ${reply}
    Should Be Equal    ${got}    ${offered}    the Reply assigned something other than the Advertise offered
    Wait For IPv6 Sessions In VPP    ${up1}    4
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/rapid-commit.json
    Wait For New Audit Clean    ${cp}    ${audits}
    IPv6 Sessions In VPP Should Be    ${up1}    4

The Release Frees Both Arms And Ends The Session
    [Documentation]    rfc9915 18.3.7 (DH6-121, DH6-122): the Release
    ...    names both IAs, the Reply carries Success, the arms are
    ...    freed and the v6-only session (no IPv4 arm to keep) ends.
    ${reply} =    Client Release    ${subscribers}    ${dual}    ${mac-a}    ${server}    --na-addr ${address} --pd-prefix ${prefix}
    Reply6 Should Be    ${reply}    reply
    Top Status Should Be    ${reply}    Success
    Wait For Log Line    ${cp}    "msg":"dhcpv6 release"    5s    ac-1/${mac-a}
    Wait For IPv6 Sessions In VPP    ${up1}    3

*** Keywords ***
PD-Only Session Should Be In VPP
    [Documentation]    bng_ipoe prints a session with no IA_NA as the
    ...    client MAC followed by its delegated prefix alone.
    [Arguments]    ${up}    ${mac}    ${prefix}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    Should Match Regexp    ${out}    client ${mac} pd ${prefix} vrf    no PD-only session for ${mac} with ${prefix}: ${out}

Deploy Client Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Client Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    15-dhcpv6-client    ${cover-nodes}
