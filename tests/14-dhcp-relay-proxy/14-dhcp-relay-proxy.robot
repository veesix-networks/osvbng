# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Phase 1 step 5 exit and step 6 part 3 (ADR 0039, ADR 0040 points 8 to
11; design/dhcpv4-relay-and-proxy.md "The lab", design/dhcpv6-ipoe.md
"tests/14-dhcp-relay-proxy's IPv6 half"; research/dhcpv4-ipoe.md
DH4-31 to DH4-64, the DH6 relay rows; v0 suite 07 on the two-UP group
of tests/03): DHCPv4 and DHCPv6 relay and relay-proxy as modes of the
ipoe frontend, the CP relaying through the active member over the
server CPRi with giaddr the group gateway (10.1.1.1) and the
Relay-forward's link-address and source the IPv6 gateway
(2001:db8:1::1), to two Kea 3 servers (kea-dhcp4 and kea-dhcp6) behind
the FRR core, each holding its own pools inside the group's advertised
prefixes and answering only for its own leases. FreeRADIUS admits by
the access node's option 82 circuit id, which bngblaster inserts
(DH4-21), once per dual-stack session; the scripted clients drive the
circuits bngblaster cannot: an untrusted circuit, a circuit whose
profile inserts our own options, a plain trusted one, a proxied one
for the IPv6 half and a local user with a static IPv6 address.

The design docs' case tables are what this suite proves, case by case:
relayed and proxied dual-stack sessions online with Kea's addresses,
giaddr, the link-address and the relay options as Kea recorded them,
the proxy's identifier and capped client lease in both families, local
and forwarded renewals around the upstream's T1, the untrusted discard,
our insertion and its strip, a pre-relayed request and the hops
threshold, delivery per the broadcast flag, the framed-address
conflicts counted, a switchover in both directions with
sessions-flapped 0 (DH4-62), the CP restarted mid-lease, one Kea
paused, a RELEASE and an IPv6 Release, an upstream NAK and a status
inside an IA, INFORM and DECLINE under each mode.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../dhcpclient.robot
Resource            ../dhcp6client.robot
Resource            ../l2tp.robot

Suite Setup         Deploy Relay Lab
Suite Teardown      Destroy Relay Lab

*** Variables ***
${lab-name}         osvbng-dhcp-relay-proxy
${lab-file}         ${CURDIR}/14-dhcp-relay-proxy.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${kea1}             clab-${lab-name}-kea1
${kea2}             clab-${lab-name}-kea2
${pppclient}        clab-${lab-name}-pppclient
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${session-count}    2
${virtual-mac}      02:00:5e:00:01:01
${gateway}          10.1.1.1
${pool}             10.1.1.0/24
${kea1-ip}          10.100.4.2
${kea2-ip}          10.100.5.2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The scripted client's circuits: the untrusted one (500), the one
# whose profile inserts our option 82 (600) and the plain one (700).
${iface-untrusted}  eth1.500
${iface-insert}     eth1.600
${iface-plain}      eth1.700
${mac-untrusted}    02:00:00:00:05:01
${mac-insert}       02:00:00:00:06:01
${mac-plain}        02:00:00:00:07:01
# A second subscriber on the proxied N:1 circuit (400), driven by the
# scripted client beside bngblaster's, with the access node's option
# 82 the RADIUS policy admits by; acc1:400 is the user whose
# Framed-IP-Address disagrees with Kea (DH4-63).
${iface-proxy}      eth1.400
${mac-proxy}        02:00:00:00:04:01
${opt82-proxy}      --circuit-id acc1:400 --remote-id DEV-9
${kea-leases}       /var/lib/kea/kea-leases4.csv
# Kea's lease file holds the relay-agent-info it received as upper-case
# hex in the lease's user context (store-extended-info): the circuit id
# bngblaster inserts for VLAN 300 and the one our profile renders for
# the insert circuit ($port$:$svlan$.$cvlan$ with no inner tag). Ours
# is sub-option 1 with its length (11, "access0:600", no trailing
# separator, #316) and the head of sub-option 2 (17, the client MAC)
# right after it, so the match is the exact value, never a prefix.
${hex-acc1-300}     616363313A333030
${hex-access0-600}  010B616363657373303A3630300211
# The IPv6 half (design/dhcpv6-ipoe.md "tests/14-dhcp-relay-proxy's
# IPv6 half"): the group's IPv6 gateway, the two kea-dhcp6 servers and
# their pinned DUIDs (DUID-EN under enterprise 1, "kea1" and "kea2"),
# our DUID-EN (enterprise 66471, "lab-bng"), the lease file, the
# scripted IPv6 clients' circuits and MACs; the relay options as Kea
# records them in the lease's relay-info (upper-case hex): Interface-Id
# "ac-relay" (option 18), option 79's header (type 1), our Remote-ID
# under enterprise 66471 (0x010397) and our Subscriber-ID "access0:600".
${gateway6}         2001:db8:1::1
${kea1-ip6}         2001:db8:fe:4::2
${kea2-ip6}         2001:db8:fe:5::2
${kea1-duid}        0002000000016b656131
${kea2-duid}        0002000000016b656132
${our-duid}         0002000103a76c61622d626e67
${kea-leases6}      /var/lib/kea/kea-leases6.csv
${iface-proxy6}     eth1.450
${mac-proxy6}       02:00:00:00:04:50
${iface-static6}    eth1.750
${mac-static6}      02:00:00:00:07:50
${mac-plain6}       02:00:00:00:07:16
# The relayed client whose exchange is held across a switchover: its
# own MAC on the plain circuit, so no other case's lease is its.
${mac-held6}        02:00:00:00:07:17
# The relayed client both Kea servers send the Server Unicast option
# to (their class server-unicast tests its DUID-LL).
${mac-unicast6}     02:00:00:00:07:18
${hex6-ac-relay}    0012000861632D72656C6179
${hex6-option79}    004F00080001
${hex6-subscriber}  0026000B616363657373303A363030

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Both Members Peer With The Core
    [Documentation]    ADR 0038 points 1 and 7, as tests/03: two Full
    ...    adjacencies and two Established sessions on the core, so
    ...    Kea's replies to giaddr have a path to the active member.
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

Both Kea Servers Are Running
    [Documentation]    ADR 0039 point 8, ADR 0040 point 8: the two
    ...    upstream servers, each with its own pools inside the group's
    ...    prefixes, kea-dhcp4 and kea-dhcp6 in each.
    FOR    ${kea}    IN    ${kea1}    ${kea2}
        Wait Until Keyword Succeeds    30s    1s
        ...    Docker Exec Should Succeed    ${kea}    pgrep -c kea-dhcp4
        Wait Until Keyword Succeeds    30s    1s
        ...    Docker Exec Should Succeed    ${kea}    pgrep -c kea-dhcp6
    END

The Core Reaches Both Kea Servers
    [Documentation]    The server links are the core's own: Kea's reply
    ...    to the gateway enters the core here and leaves by its best
    ...    path toward the active member, in both families.
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${core}    ping -c 1 -W 1 ${kea1-ip}
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${core}    ping -c 1 -W 1 ${kea2-ip}
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${core}    ping -6 -c 1 -W 1 ${kea1-ip6}
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${core}    ping -6 -c 1 -W 1 ${kea2-ip6}

# --- Online through up1: relay and proxy by bngblaster ---

Relayed And Proxied Sessions Come Online With Kea's Address Through up1
    [Documentation]    DH4-22, DH4-35, DH4-51 to DH4-54: the DISCOVER is
    ...    admitted (FreeRADIUS by the circuit id) then forwarded to
    ...    both servers; the session installs at the ACK with the
    ...    address Kea granted, inside a server's pool, never the CP's.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For Sessions In VPP    ${up2}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}
    ${fanout} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "servers":2
    Should Be True    ${fanout} >= 4    every DISCOVER and REQUEST goes to both servers (${fanout} relayed lines)
    ${relayed} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":5    "mode":"RELAY"
    ${proxied} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":5    "mode":"PROXY"
    Should Be Equal As Integers    ${relayed}    1    one relayed ACK installed a session
    Should Be Equal As Integers    ${proxied}    1    one proxied ACK installed a session
    ${line} =    Last Log Line    ${cp}    "msg":"dhcp reply","type":5    "mode":"RELAY"
    ${ip} =    Get Regexp Matches    ${line}    "ip":"(10\\.1\\.1\\.\\d+)"    1
    Set Suite Variable    ${relay-address}    ${ip}[0]
    ${line} =    Last Log Line    ${cp}    "msg":"dhcp reply","type":5    "mode":"PROXY"
    ${ip} =    Get Regexp Matches    ${line}    "ip":"(10\\.1\\.1\\.\\d+)"    1
    Set Suite Variable    ${proxy-address}    ${ip}[0]
    Address Should Be Keas    ${relay-address}
    Address Should Be Keas    ${proxy-address}

# --- The IPv6 half (design/dhcpv6-ipoe.md, ADR 0040 points 8 to 11) ---

Relayed And Proxied Dual-Stack Sessions Come Online Through up1
    [Documentation]    DH6-272, DH6-277, DH6-280, DH6-281, DH6-5,
    ...    DH6-138, DH6-139: the same two sessions hold IPv6 from Kea
    ...    through the Relay-forward (every Solicit and Request to both
    ...    servers, one admission per dual-stack session), the IA_NA
    ...    address and the delegated prefix installed on both members
    ...    and both families' flows verified.
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}    prefix=2001:db8:1
    Wait For IPv6 Sessions In VPP    ${up2}    ${session-count}    prefix=2001:db8:1
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=6
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        ${pd} =    Session Info Field    ${subscribers}    ${id}    ipv6-delegated-prefix
        Should Not Be Empty    ${pd}    session ${id} holds no delegated prefix
        Should Start With    ${pd}    2001:db8:1    session ${id}'s prefix ${pd} is not Kea's
    END
    ${fanout} =    Count Log Lines    ${cp}    "msg":"dhcpv6 relayed"    "servers":2
    Should Be True    ${fanout} >= 4    every Solicit and Request goes to both servers (${fanout} relayed lines)
    ${relayed} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply"    "mode":"RELAY"
    ${proxied} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply"    "mode":"PROXY"
    Should Be True    ${relayed} >= 1    no relayed IPv6 Reply installed a session
    Should Be True    ${proxied} >= 1    no proxied IPv6 Reply installed a session
    ${line} =    Last Log Line    ${cp}    "msg":"dhcpv6 reply"    "mode":"RELAY"
    ${ip} =    Get Regexp Matches    ${line}    "ipv6":"(2001:db8:1:[0-9a-f:]+)"    1
    Set Suite Variable    ${relay-address6}    ${ip}[0]
    ${pd} =    Get Regexp Matches    ${line}    "prefix":"(2001:db8:1[0-9a-f:]+/56)"    1
    Set Suite Variable    ${relay-prefix6}    ${pd}[0]
    Address6 Should Be Keas    ${relay-address6}
    ${requests} =    Count Log Lines    ${freeradius}    Access-Request
    Should Be True    ${requests} <= ${session-count} + 2    one Access-Request per dual-stack session (${requests})

The Relay's Per-Server Counters Count The Forward And The Reply
    [Documentation]    DH4-64, OS-38 (ADR 0044 point 7; design/dhcpv4-
    ...    relay-and-proxy.md "Counters"): the relaying profile's
    ...    server list carries, per server and family, the requests
    ...    forwarded to it, the replies matched to a transaction and
    ...    the time of the last one; every request went to both
    ...    servers and both answered, nothing has timed out (a timeout
    ...    is counted when a key's next transaction begins after the
    ...    earlier one aged out unanswered by the server).
    FOR    ${family}    ${kea1-addr}    ${kea2-addr}    IN    ipv4    ${kea1-ip}    ${kea2-ip}    ipv6    ${kea1-ip6}    ${kea2-ip6}
        ${one} =    Relay Server State    ${cp}    dhcp-relay    ${family}    ${kea1-addr}
        ${two} =    Relay Server State    ${cp}    dhcp-relay    ${family}    ${kea2-addr}
        Should Be Equal    ${one}[address]    ${kea1-addr}
        Should Be True    ${one}[counters][forwarded] > 0 and ${one}[counters][replies] > 0    kea1 ${family}: ${one}
        Should Be True    ${two}[counters][forwarded] > 0 and ${two}[counters][replies] > 0    kea2 ${family}: ${two}
        Should Be Equal As Integers    ${one}[counters][forwarded]    ${two}[counters][forwarded]    every request goes to both servers (${family}): ${one} ${two}
        Should Be Equal As Integers    ${one}[counters][timeouts]    0    kea1 timed out (${family}): ${one}
        Should Be Equal As Integers    ${two}[counters][timeouts]    0    kea2 timed out (${family}): ${two}
        Should Be True    int(${one}[last-reply-at]) > 0 and int(${two}[last-reply-at]) > 0    no last-reply-at (${family})
    END

Kea Sees The Group Gateway As Link-Address With Our Interface-Id And Option 79
    [Documentation]    DH6-139, DH6-140, DH6-224, DH6-182, DH6-183 (rfc9915
    ...    19.1.1, rfc6939 5): the relayed session's lease at Kea records
    ...    our level's relay-info: hop 0, link-address 2001:db8:1::1,
    ...    the Interface-Id "ac-relay" and the Client Link-Layer Address
    ...    option (type 1), the peer-address the client's link-local.
    ${lease} =    Kea6 Lease    ${relay-address6}
    ${upper} =    Convert To Upper Case    ${lease}
    Should Contain    ${lease}    "link": "2001:db8:1::1"    Kea's lease lacks our link-address: ${lease}
    Should Contain    ${lease}    "hop": 0    Kea's lease lacks hop 0: ${lease}
    Should Contain    ${upper}    ${hex6-ac-relay}    Kea's lease lacks our Interface-Id: ${lease}
    Should Contain    ${upper}    ${hex6-option79}    Kea's lease lacks the Client Link-Layer Address option: ${lease}
    Should Contain    ${lease}    "peer": "fe80:    Kea's lease lacks the client's link-local as peer: ${lease}
    ${pd-address} =    Evaluate    "${relay-prefix6}".split("/")[0]
    ${pd} =    Kea6 Lease    ${pd-address}
    Should Contain    ${pd}    "link": "2001:db8:1::1"    Kea's prefix lease lacks our link-address: ${pd}

Our Remote-Id And Subscriber-Id Are Inserted From Portable Variables
    [Documentation]    DH6-187, DH6-188, DH6-190, DH6-191 (rfc4649 4,
    ...    rfc4580 3; ADR 0040 point 8): on the insert circuit the profile
    ...    renders the Remote-ID from the client MAC under the veesix
    ...    enterprise number and the Subscriber-ID from the port role
    ...    name and the tag (access0:600), option 79 off; Kea records both
    ...    in the lease's relay-info and grants from its pool.
    ${reply} =    Client Four-Message Exchange    ${subscribers}    ${iface-insert}    ${mac-insert}    --no-pd
    ${address} =    IA NA Address    ${reply}
    Address6 Should Be Keas    ${address}
    Should Be Equal    ${reply}[server_id]    ${kea1-duid}    under RELAY the Server Identifier is the upstream's
    ${lease} =    Kea6 Lease    ${address}
    ${upper} =    Convert To Upper Case    ${lease}
    ${mac-hex} =    Evaluate    "${mac-insert}".encode().hex().upper()
    Should Contain    ${upper}    00250015000103A7${mac-hex}    Kea's lease lacks our Remote-ID: ${lease}
    Should Contain    ${upper}    ${hex6-subscriber}    Kea's lease lacks our Subscriber-ID: ${lease}
    Should Not Contain    ${upper}    ${hex6-option79}    option 79 was inserted with the leaf cleared: ${lease}
    Wait For IPv6 Sessions In VPP    ${up1}    3    prefix=2001:db8:1    pd=${False}

Proxied IPv6 Sessions Hold Our DUID And The Capped Client Lease
    [Documentation]    ADR 0040 point 10: the scripted client on the
    ...    proxied circuit sees the profile's DUID-EN as the Server
    ...    Identifier of Advertise and Reply with Preference 255, the
    ...    client lease of 60 s (Kea granted 180 s valid, 120 s
    ...    preferred) with T1 at 15 s and T2 at 45 s, and Kea's address.
    ...    The IA_NA alone: every Advertise is passed through (ADR 0039
    ...    point 10) and the scripted client takes the first, which may
    ...    be kea2's with NoPrefixAvail; bngblaster's proxied session
    ...    holds the delegated prefix (the online case).
    ${adv} =    Client Solicit    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    --no-pd
    Reply6 Should Be    ${adv}    advertise
    Should Be Equal    ${adv}[server_id]    ${our-duid}
    Should Be Equal As Integers    ${adv}[preference]    255
    Should Be Equal As Integers    ${adv}[ia_na][0][addresses][0][valid]    60
    Should Be Equal As Integers    ${adv}[ia_na][0][addresses][0][preferred]    60
    ${offered} =    IA NA Address    ${adv}
    ${reply} =    Client Request    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    ${our-duid}    --na-addr ${offered} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[server_id]    ${our-duid}
    Should Be Equal As Integers    ${reply}[ia_na][0][addresses][0][valid]    60
    Should Be Equal As Integers    ${reply}[ia_na][0][t1]    15
    Should Be Equal As Integers    ${reply}[ia_na][0][t2]    45
    ${address} =    IA NA Address    ${reply}
    Should Be Equal    ${address}    ${offered}
    Address6 Should Be Keas    ${address}
    Set Suite Variable    ${scripted-proxy-address6}    ${address}
    Wait For IPv6 Sessions In VPP    ${up1}    4    prefix=2001:db8:1    pd=${False}

A Proxied IPv6 Renewal Before The Upstream's T1 Is Answered Locally
    [Documentation]    ADR 0040 point 10 (DH4-58's twin): a Renew within
    ...    Kea's 60 s renew timer is answered from the lease record under
    ...    our DUID with the lifetimes capped at the upstream's remaining
    ...    ones; no RENEW reaches either Kea.
    ${renews} =    Kea6 Log Count    RENEW    ${mac-proxy6}
    ${reply} =    Client Renew    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    ${our-duid}    --na-addr ${scripted-proxy-address6} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[server_id]    ${our-duid}
    Should Be True    0 < ${reply}[ia_na][0][addresses][0][valid] <= 60    the local renewal's lifetime is not capped: ${reply}
    Sleep    1s    one second in which nothing may reach Kea
    ${after} =    Kea6 Log Count    RENEW    ${mac-proxy6}
    Should Be Equal As Integers    ${after}    ${renews}    a local IPv6 renewal reached Kea

A Proxied IPv6 Renewal After The Upstream's T1 Reaches Kea
    [Tags]    slow
    [Documentation]    ADR 0040 point 10: once Kea's renew timer (60 s)
    ...    has passed the Renew goes upstream under Kea's DUID; its Reply
    ...    comes down under ours with a fresh 60 s lease. The scripted
    ...    client renews once more on the way (a CPE renews at its T1 of
    ...    15 s; the client lease of 60 s would otherwise run out before
    ...    the upstream's T1), still answered locally.
    ${renews} =    Kea6 Log Count    RENEW    ${mac-proxy6}
    Sleep    40s    forty seconds into Kea's renew timer of 60 s: a renewal now is still before it
    ${reply} =    Client Renew    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    ${our-duid}    --na-addr ${scripted-proxy-address6} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[server_id]    ${our-duid}
    ${mid} =    Kea6 Log Count    RENEW    ${mac-proxy6}
    Should Be Equal As Integers    ${mid}    ${renews}    a renewal before the upstream's T1 reached Kea
    Sleep    20s    twenty more: Kea's renew timer of 60 s has passed
    ${reply} =    Client Renew    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    ${our-duid}    --na-addr ${scripted-proxy-address6} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[server_id]    ${our-duid}
    Should Be Equal As Integers    ${reply}[ia_na][0][addresses][0][valid]    60
    Wait Until Keyword Succeeds    5s    1s    Kea6 Log Count Exceeds    RENEW    ${renews}    ${mac-proxy6}

A Framed-IPv6-Address From The Local User Is Counted And Kea's Kept
    [Documentation]    ADR 0040 point 7 (DH4-63's twin): the local user
    ...    on the static circuit carries ipv6-address 2001:db8:1::250;
    ...    under RELAY the upstream allocates, the attribute is counted
    ...    and never applied nor sent as a hint, and the address is Kea's.
    ${conflicts} =    Count Log Lines    ${cp}    framed ipv6 address from aaa ignored
    ${reply} =    Client Four-Message Exchange    ${subscribers}    ${iface-static6}    ${mac-static6}    --no-pd
    ${address} =    IA NA Address    ${reply}
    Should Not Be Equal    ${address}    2001:db8:1::250    the local user's address was applied under RELAY
    Address6 Should Be Keas    ${address}
    Wait For New Log Line    ${cp}    framed ipv6 address from aaa ignored    ${conflicts}    5s

The Upstream Sees giaddr As The Group Gateway And The Access Node's Option 82
    [Documentation]    DH4-33, DH4-42 (trusted), DH4-48: Kea received
    ...    every request from giaddr 10.1.1.1, the group's gateway, and
    ...    its lease for the relayed session carries the circuit id
    ...    bngblaster inserted (acc1:300), forwarded untouched.
    ${from-gw} =    Kea Log Count    received from ${gateway}
    Should Be True    ${from-gw} >= 4    Kea saw ${from-gw} requests from giaddr ${gateway}
    ${lease} =    Kea Lease    ${relay-address}
    Should Contain    ${lease}    ${hex-acc1-300}    Kea's lease for ${relay-address} lacks the access node's circuit id: ${lease}

Proxied Sessions Hold The Gateway As Their Server And The Capped Client Lease
    [Documentation]    DH4-56, DH4-57, DH4-63: the scripted client on
    ...    the proxied circuit sees the gateway as the server
    ...    identifier of OFFER and ACK, holds the profile's 60 s client
    ...    lease (Kea granted 180 s) with T1 at 15 s, and the
    ...    Framed-IP-Address RADIUS returned for acc1:400 is counted and
    ...    not applied: the address is Kea's.
    ${conflicts} =    Count Log Lines    ${cp}    framed address from aaa ignored
    ${offer} =    Client Discover    ${subscribers}    ${iface-proxy}    ${mac-proxy}    ${opt82-proxy}
    Reply Should Be    ${offer}    offer
    Should Be Equal    ${offer}[server_id]    ${gateway}
    Should Be Equal As Integers    ${offer}[lease]    60
    ${ack} =    Client Request Selecting    ${subscribers}    ${iface-proxy}    ${mac-proxy}    ${gateway}    ${offer}[yiaddr]    ${opt82-proxy}
    Reply Should Be    ${ack}    ack
    Should Be Equal    ${ack}[server_id]    ${gateway}
    Should Be Equal As Integers    ${ack}[lease]    60
    Should Be Equal As Integers    ${ack}[t1]    15
    Should Be Equal As Integers    ${ack}[t2]    45
    Should Not Be Equal    ${ack}[yiaddr]    10.1.1.250    RADIUS's Framed-IP-Address was applied under PROXY
    Address Should Be Keas    ${ack}[yiaddr]
    Wait For New Log Line    ${cp}    framed address from aaa ignored    ${conflicts}    5s
    Set Suite Variable    ${scripted-proxy-address}    ${ack}[yiaddr]
    Wait For Sessions In VPP    ${up1}    3

A Proxied Renewal Before The Upstream's T1 Is Answered Locally
    [Documentation]    DH4-58, DH4-46: a RENEWING REQUEST unicast to the
    ...    gateway within Kea's 60 s renew timer is ACKed from the lease
    ...    record; no DHCPREQUEST reaches either Kea.
    ${requests} =    Kea Log Count    DHCPREQUEST    ${mac-proxy}
    ${local} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "mode":"PROXY","giaddr":"${gateway}","servers":2,"inserted82":false
    ${ack} =    DHCP Client    ${subscribers}    ${iface-proxy}    ${mac-proxy}
    ...    request --ciaddr ${scripted-proxy-address} --unicast ${virtual-mac},${gateway}    ${opt82-proxy}
    Reply Should Be    ${ack}    ack
    Should Be Equal    ${ack}[server_id]    ${gateway}
    Should Be Equal As Integers    ${ack}[lease]    60
    Sleep    1s    one second in which nothing may reach Kea
    ${after} =    Kea Log Count    DHCPREQUEST    ${mac-proxy}
    Should Be Equal As Integers    ${after}    ${requests}    a local renewal reached Kea
    ${forwarded} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "mode":"PROXY","giaddr":"${gateway}","servers":2,"inserted82":false
    Should Be Equal As Integers    ${forwarded}    ${local}    the renewal was forwarded before the upstream's T1

A Proxied Renewal After The Upstream's T1 Reaches Kea
    [Tags]    slow
    [Documentation]    DH4-58: once Kea's renew timer (60 s) has passed
    ...    the renewal goes upstream; Kea ACKs it to giaddr and the
    ...    proxy hands the client a fresh 60 s lease under its own
    ...    identifier.
    ${requests} =    Kea Log Count    DHCPREQUEST    ${mac-proxy}
    Sleep    61s    past Kea's renew timer of 60 s
    ${ack} =    DHCP Client    ${subscribers}    ${iface-proxy}    ${mac-proxy}
    ...    request --ciaddr ${scripted-proxy-address} --unicast ${virtual-mac},${gateway}    ${opt82-proxy}
    Reply Should Be    ${ack}    ack
    Should Be Equal    ${ack}[server_id]    ${gateway}
    Should Be Equal As Integers    ${ack}[lease]    60
    ${after} =    Kea Log Count    DHCPREQUEST    ${mac-proxy}
    Should Be True    ${after} > ${requests}    the renewal after T1 never reached Kea

# --- The scripted client's circuits ---

A Request From The Untrusted Circuit With Option 82 Is Discarded
    [Documentation]    DH4-42 (rfc3046 2.1): on the untrusted circuit a
    ...    DISCOVER carrying option 82 with giaddr zero is discarded and
    ...    counted; without it the same client is relayed and served.
    ${drops} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relay dropped"    option 82 on an untrusted circuit
    ${reply} =    Client Discover    ${subscribers}    ${iface-untrusted}    ${mac-untrusted}    --circuit-id olt-1 --remote-id DEV-5
    Reply Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    option 82 on an untrusted circuit    ${drops}    5s
    ${ack} =    Client Exchange    ${subscribers}    ${iface-untrusted}    ${mac-untrusted}
    Address Should Be Keas    ${ack}[yiaddr]

Our Option 82 Is Inserted From Portable Variables And Stripped From The Reply
    [Documentation]    DH4-41, DH4-44, DH4-48: on the insert circuit the
    ...    profile renders the circuit id from the port role name and
    ...    the tags (access0:600 on the single-tagged circuit, no
    ...    trailing separator, #316) and the remote id from the client
    ...    MAC; Kea records both in its lease; the echo is removed
    ...    before the reply reaches the client.
    ${inserted} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "inserted82":true
    ${ack} =    Client Exchange    ${subscribers}    ${iface-insert}    ${mac-insert}
    Reply Should Not Carry    ${ack}    82
    Address Should Be Keas    ${ack}[yiaddr]
    ${lease} =    Kea Lease    ${ack}[yiaddr]
    Should Contain    ${lease}    ${hex-access0-600}    Kea's lease lacks our circuit id: ${lease}
    ${mac-hex} =    Evaluate    "${mac-insert}".encode().hex().upper()
    Should Contain    ${lease}    ${mac-hex}    Kea's lease lacks our remote id: ${lease}
    ${now} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "inserted82":true
    Should Be True    ${now} >= ${inserted} + 2    option 82 was not inserted on both messages
    Set Suite Variable    ${insert-address}    ${ack}[yiaddr]

A Pre-Relayed Request Is Forwarded Without Insertion And One Over Max-Hops Is Dropped
    [Documentation]    DH4-32, DH4-34, DH4-43 (rfc1542 4.1.1, rfc3046
    ...    2.1.1): a DISCOVER already carrying a foreign giaddr is
    ...    forwarded with no option added and giaddr untouched, so Kea
    ...    answers that relay and not us (silence here); one whose hops
    ...    is over the default threshold of 4 is dropped and counted.
    ${relayed} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "inserted82":false
    ${seen} =    Kea Log Count    DHCPDISCOVER
    ${reply} =    Client Discover    ${subscribers}    ${iface-insert}    02:00:00:00:06:02    --giaddr 10.9.9.9 --hops 1
    Reply Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    "msg":"dhcpv4 relayed"    ${relayed}    5s
    Wait Until Keyword Succeeds    5s    1s    Kea Log Count Exceeds    DHCPDISCOVER    ${seen}
    ${drops} =    Count Log Lines    ${cp}    hops over max-hops
    ${reply} =    Client Discover    ${subscribers}    ${iface-plain}    02:00:00:00:07:02    --hops 5
    Reply Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    hops over max-hops    ${drops}    5s

A Relayed Reply Is Delivered Per The Broadcast Flag
    [Documentation]    DH4-39, DH4-40 (rfc1542 4.1.2): with the
    ...    BROADCAST bit the OFFER arrives as a limited broadcast to the
    ...    link broadcast address; without it as a unicast to yiaddr
    ...    and the client's MAC. Under RELAY the server identifier is
    ...    the upstream's own.
    ${offer} =    Client Discover    ${subscribers}    ${iface-plain}    02:00:00:00:07:03    --broadcast
    Reply Should Be    ${offer}    offer
    Should Be Equal    ${offer}[dst_ip]    255.255.255.255
    Should Be Equal    ${offer}[dst_mac]    ff:ff:ff:ff:ff:ff
    ${offer} =    Client Discover    ${subscribers}    ${iface-plain}    ${mac-plain}
    Reply Should Be    ${offer}    offer
    Should Be Equal    ${offer}[dst_ip]    ${offer}[yiaddr]
    Should Be Equal    ${offer}[dst_mac]    ${mac-plain}
    Should Be Equal    ${offer}[giaddr]    ${gateway}
    Should Contain Any    ${offer}[server_id]    ${kea1-ip}    ${kea2-ip}    under RELAY the server identifier is the upstream's
    ${ack} =    Client Request Selecting    ${subscribers}    ${iface-plain}    ${mac-plain}    ${offer}[server_id]    ${offer}[yiaddr]
    Reply Should Be    ${ack}    ack
    Set Suite Variable    ${plain-address}    ${ack}[yiaddr]
    Set Suite Variable    ${plain-server}    ${ack}[server_id]

# --- Resilience: the group moves with every session ---

Switchover To up2 Keeps Every Relayed And Proxied Session And Renewals Follow
    [Documentation]    DH4-62, DH4-29 (ADR 0039 points 1 and 7): the
    ...    group moves to up2 with bngblaster's sessions untouched; the
    ...    proxied session's next renewal (T1 at 15 s) is punted through
    ...    up2 and answered, and Kea's replies follow the gateway to the
    ...    new active member (a relayed renewal arrives at 60 s).
    ${through-up2} =    Punts Through    ${cp}    up-lab-2
    ${acks} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":5
    ${replies6} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait Until Keyword Succeeds    30s    0.5s    SRG State In VPP Should Be    ${up2}    active
    Wait Until Keyword Succeeds    30s    0.5s    SRG State In VPP Should Be    ${up1}    backup
    Wait Until Keyword Succeeds    30s    1s    Punts Through Exceed    ${cp}    up-lab-2    ${through-up2}
    Wait For New Log Line    ${cp}    "msg":"dhcp reply","type":5    ${acks}    90s
    # ADR 0040 point 8: the Relay-forward's link-address is the group's
    # gateway, so Kea's Relay-reply to an IPv6 renewal follows the
    # gateway's advertisement to up2 and is punted there.
    Wait For New Log Line    ${cp}    "msg":"dhcpv6 reply"    ${replies6}    90s
    Verify No Session Flaps    ${subscribers}
    ${naks} =    Count Log Lines    ${cp}    "msg":"dhcp nak
    Should Be Equal As Integers    ${naks}    0    a renewal was NAKed across the move
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=6

Switchover Back To up1
    ${through-up1} =    Punts Through    ${cp}    up-lab-1
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait Until Keyword Succeeds    30s    0.5s    SRG State In VPP Should Be    ${up1}    active
    Wait Until Keyword Succeeds    30s    0.5s    SRG State In VPP Should Be    ${up2}    backup
    Wait Until Keyword Succeeds    30s    1s    Punts Through Exceed    ${cp}    up-lab-1    ${through-up1}
    Verify No Session Flaps    ${subscribers}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=6

A Relay-Reply To A Forward Sent Before A Switchover Is Delivered Through The New Active Member
    [Documentation]    Rule 10, ADR 0040 point 8 (design/dhcpv6-ipoe.md
    ...    "Restore and failover": the transaction record names no
    ...    member). Both servers are paused so a relayed client's one
    ...    message is forwarded through the active member and waits
    ...    unanswered; the group moves; the servers resume, and the
    ...    Relay-reply follows the gateway to the new active member,
    ...    finds the record and is delivered through that member. The
    ...    client sends each message once (rfc9915 15's retransmission
    ...    would hide a lost reply), within the record's 10 s
    ...    transaction-timeout. A Solicit is held across the move to
    ...    up2 and the session's Renew across the move back to up1.
    [Teardown]    Resume Kea And Return The Group To up1
    ${n} =    IPv6 Sessions In VPP    ${up1}    2001:db8:1    ${False}
    ${adv} =    Exchange Held Across A Move    ${up1}    ${up2}    active-up2.json    solicit --no-pd
    Reply6 Should Be    ${adv}    advertise
    ${offered} =    IA NA Address    ${adv}
    Address6 Should Be Keas    ${offered}
    ${reply} =    Client Request    ${subscribers}    ${iface-plain}    ${mac-held6}    ${adv}[server_id]    --na-addr ${offered} --no-pd
    Reply6 Should Be    ${reply}    reply
    Wait For IPv6 Sessions In VPP    ${up2}    ${n + 1}    prefix=2001:db8:1    pd=${False}
    Wait For IPv6 Sessions In VPP    ${up1}    ${n + 1}    prefix=2001:db8:1    pd=${False}
    ${renewed} =    Exchange Held Across A Move    ${up2}    ${up1}    active-up1.json    renew --server ${adv}[server_id] --na-addr ${offered} --no-pd
    Reply6 Should Be    ${renewed}    reply
    Should Be Equal    ${renewed}[server_id]    ${adv}[server_id]
    ${address} =    IA NA Address    ${renewed}
    Should Be Equal    ${address}    ${offered}
    Should Be True    ${renewed}[ia_na][0][addresses][0][valid] > 0    the renewal held across the move retired the address: ${renewed}
    ${released} =    Client Release    ${subscribers}    ${iface-plain}    ${mac-held6}    ${adv}[server_id]    --na-addr ${offered} --no-pd
    Reply6 Should Be    ${released}    reply
    Wait For IPv6 Sessions In VPP    ${up1}    ${n}    prefix=2001:db8:1    pd=${False}
    Verify No Session Flaps    ${subscribers}

The CP Restarted Mid-Lease Serves The Next Proxied Renewal From The Record
    [Documentation]    DH4-59 (ADR 0031): the lease record's upstream
    ...    arm replays, so the scripted client's renewal after the
    ...    restart is answered under the gateway's identifier, locally
    ...    or through Kea depending on where the upstream's T1 stands,
    ...    never NAKed; a reply for a transaction the restart lost is
    ...    dropped and counted, not misdelivered.
    Scripted Proxy Lease Is Bound
    # docker logs survive the restart, so the waits below count past
    # the previous life's lines: a plain presence wait let the cases
    # that follow run before the UPs had re-associated and synced.
    ${restored} =    Count Log Lines    ${cp}    leases restored
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    leases restored    ${restored}    60s
    Wait For UP Attached    ${up1}
    Wait For New Audit Clean    ${cp}    ${audits}
    # The CPRi reconnects on its own schedule after the SCi (ADR 0010),
    # so the first renewal may find no stream; a client retransmits.
    Wait Until Keyword Succeeds    30s    2s    Proxied Renewal Is Acked From The Record

The CP Restarted Mid-Lease Serves The Next Proxied IPv6 Renewal From The Record
    [Documentation]    ADR 0040 point 10, the lease record's upstream arm
    ...    per IPv6 lease: the scripted proxied client takes a fresh
    ...    lease (its earlier one ran out, nothing renews it between
    ...    cases), the CP restarts, and the IPv6 Renew after the restart
    ...    is answered under our DUID from the replayed record, locally
    ...    or through Kea depending on where the upstream's T1 stands,
    ...    never NoBinding.
    ${reply} =    Client Four-Message Exchange    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    --no-pd
    Should Be Equal    ${reply}[server_id]    ${our-duid}
    ${address} =    IA NA Address    ${reply}
    Set Suite Variable    ${scripted-proxy-address6}    ${address}
    ${restored} =    Count Log Lines    ${cp}    leases restored
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    leases restored    ${restored}    60s
    Wait For UP Attached    ${up1}
    Wait For New Audit Clean    ${cp}    ${audits}
    Wait Until Keyword Succeeds    30s    2s    Proxied IPv6 Renewal Is Answered From The Record

# --- Servers and endings ---

With kea1 Paused A New IPv6 Session Comes Up Through kea2 And NoPrefixAvail Is Relayed Inside The IA
    [Documentation]    DH6-135 (the server list), DH6-129 at the upstream
    ...    (ADR 0039 point 5 carried over): every Solicit still goes to
    ...    both servers; with kea1 paused the only Advertise is kea2's,
    ...    whose IA_PD carries NoPrefixAvail (kea2 has no pd-pool) while
    ...    its IA_NA offers an address, relayed unchanged under kea2's
    ...    DUID; the Request for the address alone draws the Reply and
    ...    the session installs with the address alone; the CP counts
    ...    kea1's silence as a timeout.
    Run Process    docker    pause    ${kea1}
    ${adv} =    Client Solicit    ${subscribers}    ${iface-plain}    ${mac-plain6}
    Reply6 Should Be    ${adv}    advertise
    Should Be Equal    ${adv}[server_id]    ${kea2-duid}
    IA PD Status Should Be    ${adv}    NoPrefixAvail
    ${offered} =    IA NA Address    ${adv}
    ${reply} =    Client Request    ${subscribers}    ${iface-plain}    ${mac-plain6}    ${kea2-duid}    --na-addr ${offered} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[server_id]    ${kea2-duid}
    ${address} =    IA NA Address    ${reply}
    Should Be Equal    ${address}    ${offered}
    Address6 Should Be Keas    ${address}
    Set Suite Variable    ${plain-address6}    ${address}
    Run Process    docker    unpause    ${kea1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${kea1}    pgrep -c kea-dhcp6

An IPv6 Release Reaches Kea And The Arms End
    [Documentation]    DH6-121 (rfc9915 18.3.7; TR-459 4.5.35): the
    ...    Release is forwarded to both servers, Kea logs it and answers
    ...    Success, which is relayed, and the IPv6 arms end (the plain
    ...    client holds no IPv4 arm, so its session ends).
    ${releases} =    Kea6 Log Count    RELEASE
    ${n} =    IPv6 Sessions In VPP    ${up1}    2001:db8:1    ${False}
    ${reply} =    Client Release    ${subscribers}    ${iface-plain}    ${mac-plain6}    ${kea2-duid}    --na-addr ${plain-address6} --no-pd
    Reply6 Should Be    ${reply}    reply
    Top Status Should Be    ${reply}    Success
    Wait Until Keyword Succeeds    5s    1s    Kea6 Log Count Exceeds    RELEASE    ${releases}
    Wait For Log Line    ${cp}    "msg":"dhcpv6 release"    5s    forwarded upstream
    Wait For IPv6 Sessions In VPP    ${up1}    ${n - 1}    prefix=2001:db8:1    pd=${False}

An IPv6 Decline Reaches Kea
    [Documentation]    DH6-123 (rfc9915 18.3.8): the Decline is forwarded
    ...    under both modes with the upstream's identifier restored under
    ...    PROXY, Kea logs it and answers, the IA_NA arm ends.
    ${reply} =    Client Four-Message Exchange    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    --no-pd
    ${address} =    IA NA Address    ${reply}
    ${declines} =    Kea6 Log Count    DECLINE
    ${declined} =    Count Log Lines    ${cp}    ipv6 address declined by subscriber
    ${reply} =    dhcp6client.Client Decline    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    ${our-duid}    --na-addr ${address} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[server_id]    ${our-duid}
    Wait Until Keyword Succeeds    5s    1s    Kea6 Log Count Exceeds    DECLINE    ${declines}
    Wait For New Log Line    ${cp}    ipv6 address declined by subscriber    ${declined}    5s

A Relayed Client Sent The Server Unicast Option Renews And Releases Through The Relay
    [Documentation]    ADR 0145 (rfc9915 16, 19.1.1, 19.2, 21.12; rfc8415
    ...    18.2.4, 18.2.7; DH6-160, DH6-223, DH6-473): an upstream that
    ...    still sends the Server Unicast option is relayed whole, and
    ...    a client that honours it renews and releases by unicast from
    ...    its leased address to the server's own. The user plane hands
    ...    that datagram to the control plane whatever its destination,
    ...    and the relay forwards it as it forwards a multicast one:
    ...    Kea answers the Renew through the relay, and the Release
    ...    ends the session when it is sent. Discarded, as it was, the
    ...    Renew waited for the rebinding time and the Release was
    ...    never heard: the session stayed until its lease ran out
    ...    (osvbng #1039). On the circuit with one server. A Renew to
    ...    an address that is not the circuit's server is discarded
    ...    still.
    ${adv} =    Client Solicit    ${subscribers}    ${iface-insert}    ${mac-unicast6}    --no-pd
    Reply6 Should Be    ${adv}    advertise
    Should Be Equal    ${adv}[server_id]    ${kea1-duid}
    # A relayed Advertise leaves from the group's link-local too
    # (osvbng #1041); the Reply to a unicast Renew, below, from the
    # gateway's global address to the leased one.
    Should Start With    ${adv}[src]    fe80::    the relayed Advertise left from ${adv}[src]
    ${address} =    IA NA Address    ${adv}
    ${reply} =    Client Request    ${subscribers}    ${iface-insert}    ${mac-unicast6}    ${kea1-duid}    --na-addr ${address} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Contain    ${reply}[option_codes]    ${12}    the relay did not pass the Server Unicast option: ${reply}
    ${renews} =    Kea6 Log Count    RENEW    ${mac-unicast6}
    ${releases} =    Kea6 Log Count    RELEASE    ${mac-unicast6}
    ${drops} =    Count Log Lines    ${cp}    unicast client message
    ${punted} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input6    dhcp_punt
    ${stray} =    Client Renew    ${subscribers}    ${iface-insert}    ${mac-unicast6}    ${kea1-duid}
    ...    --na-addr ${address} --no-pd --unicast ${kea2-ip6}    --link-local ${address} --dst-mac ${virtual-mac}
    Reply6 Should Be Silence    ${stray}
    Wait For New Log Line    ${cp}    unicast client message    ${drops}    5s
    ${renew} =    Client Renew    ${subscribers}    ${iface-insert}    ${mac-unicast6}    ${kea1-duid}
    ...    --na-addr ${address} --no-pd --unicast ${kea1-ip6}    --link-local ${address} --dst-mac ${virtual-mac}
    Reply6 Should Be    ${renew}    reply
    Should Be Equal    ${renew}[server_id]    ${kea1-duid}
    ${bound} =    IA NA Address    ${renew}
    Should Be Equal    ${bound}    ${address}
    Should Be Equal    ${renew}[dst]    ${address}    the renew's reply did not return to the address it came from
    Should Be Equal    ${renew}[src]    ${gateway6}    the reply to the leased address left from ${renew}[src]
    Node Error Count Exceeds    ${cp}    up-lab-1    bng-ipoe-input6    dhcp_punt    ${punted}
    Kea6 Log Count Exceeds    RENEW    ${renews}    ${mac-unicast6}
    IPoE Client Should Be Programmed    ${up1}    ${mac-unicast6}
    ${release} =    Client Release    ${subscribers}    ${iface-insert}    ${mac-unicast6}    ${kea1-duid}
    ...    --na-addr ${address} --no-pd --unicast ${kea1-ip6}    --link-local ${address} --dst-mac ${virtual-mac}
    Reply6 Should Be    ${release}    reply
    Kea6 Log Count Exceeds    RELEASE    ${releases}    ${mac-unicast6}
    Wait Until Keyword Succeeds    5s    200ms    IPoE Client Should Not Be Programmed    ${up1}    ${mac-unicast6}

With kea1 Stopped A New Session Comes Up Through kea2
    [Documentation]    DH4-35, DH4-64 (ADR 0039 point 5): every request
    ...    still goes to both servers; the client selects the only
    ...    OFFER, kea2's, and the CP counts kea1's silence as a timeout
    ...    rather than skipping it.
    # Paused, not stopped: a stopped containerlab node loses its links
    # on restart; a paused one keeps them and answers nothing.
    Run Process    docker    pause    ${kea1}
    ${ack} =    Client Exchange    ${subscribers}    ${iface-plain}    02:00:00:00:07:04
    Should Be Equal    ${ack}[server_id]    ${kea2-ip}
    Address Should Be Keas    ${ack}[yiaddr]
    Run Process    docker    unpause    ${kea1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${kea1}    pgrep -c kea-dhcp4

A Relayed Renewal Unicast To The Server Passes Through The Relay
    [Documentation]    DH4-46 (rfc2131 4.3.2, 4.4.5; TR-459 A.5.1): a
    ...    client renews by a unicast to the server that leased it,
    ...    which under RELAY is Kea and not this node. The user plane
    ...    hands it to the control plane whatever its destination, the
    ...    relay fills giaddr, and Kea's ACK comes back through the
    ...    relay, so the binding's expiry moves with the lease. Routed
    ...    past the control plane instead, the session lost its
    ...    address at the first expiry of a lease the client had
    ...    renewed (tests/55-scale-mlx5's relay wave).
    ${relayed} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "mode":"RELAY"
    ${ack} =    DHCP Client    ${subscribers}    ${iface-plain}    ${mac-plain}
    ...    request --ciaddr ${plain-address} --unicast ${virtual-mac},${plain-server}
    Reply Should Be    ${ack}    ack
    Should Be Equal    ${ack}[giaddr]    ${gateway}
    Should Be Equal    ${ack}[yiaddr]    ${plain-address}
    ${now} =    Count Log Lines    ${cp}    "msg":"dhcpv4 relayed"    "mode":"RELAY"
    Should Be True    ${now} > ${relayed}    the renewal did not pass through the relay

A Release Reaches Kea And The Session Ends
    [Documentation]    DH4-54, DH4-60 (TR-459 4.5.35; rfc2131 4.4.6): the
    ...    RELEASE, unicast to the server as a client sends it, is
    ...    forwarded to both servers, Kea logs it, and the session ends
    ...    with User Request.
    ${releases} =    Kea Log Count    DHCPRELEASE
    ${n} =    Sessions In VPP    ${up1}
    ${reply} =    DHCP Client    ${subscribers}    ${iface-plain}    ${mac-plain}
    ...    release --server ${plain-server} --ciaddr ${plain-address} --unicast ${virtual-mac},${plain-server}
    Reply Should Be Silence    ${reply}
    Wait Until Keyword Succeeds    5s    1s    Kea Log Count Exceeds    DHCPRELEASE    ${releases}
    Wait For Sessions In VPP    ${up1}    ${n - 1}
    Wait For Log Line    ${cp}    "msg":"dhcp release"    5s

INFORM And DECLINE Under Each Mode
    [Documentation]    DH4-60, DH4-36: an INFORM is relayed to Kea under
    ...    RELAY (Kea's ACK comes back to ciaddr) and answered locally
    ...    under PROXY; a DECLINE is forwarded under both and ends the
    ...    attempt with the upstream withholding the address.
    Scripted Proxy Lease Is Bound
    ${informs} =    Kea Log Count    DHCPINFORM
    ${ack} =    Client Inform    ${subscribers}    ${iface-proxy}    ${mac-proxy}    ${scripted-proxy-address}    ${opt82-proxy}
    Reply Should Be    ${ack}    ack
    Should Be Equal    ${ack}[server_id]    ${gateway}
    Reply Should Not Carry    ${ack}    51
    Sleep    1s    one second in which nothing may reach Kea
    ${after} =    Kea Log Count    DHCPINFORM
    Should Be Equal As Integers    ${after}    ${informs}    the proxy forwarded an INFORM
    ${ack} =    Client Exchange    ${subscribers}    ${iface-plain}    02:00:00:00:07:06
    # The INFORM is sourced from the address (rfc2131 4.4.3); the
    # client's final check of it (3.1 step 5) is the wait for the UP's
    # install, which the CP's ACK does not wait for.
    Wait For Address In VPP    ${up1}    ${ack}[yiaddr]
    ${reply} =    Client Inform    ${subscribers}    ${iface-plain}    02:00:00:00:07:06    ${ack}[yiaddr]
    Reply Should Be    ${reply}    ack
    Reply Should Not Carry    ${reply}    51
    Wait Until Keyword Succeeds    5s    1s    Kea Log Count Exceeds    DHCPINFORM    ${informs}
    ${declines} =    Kea Log Count    DHCPDECLINE
    ${declined} =    Count Log Lines    ${cp}    address declined by subscriber
    ${reply} =    dhcpclient.Client Decline    ${subscribers}    ${iface-plain}    02:00:00:00:07:06    ${ack}[server_id]    ${ack}[yiaddr]
    Reply Should Be Silence    ${reply}
    Wait Until Keyword Succeeds    5s    1s    Kea Log Count Exceeds    DHCPDECLINE    ${declines}
    Wait For New Log Line    ${cp}    address declined by subscriber    ${declined}    5s
    ${reply} =    dhcpclient.Client Decline    ${subscribers}    ${iface-proxy}    ${mac-proxy}    ${gateway}    ${scripted-proxy-address}    ${opt82-proxy}
    Reply Should Be Silence    ${reply}
    Wait Until Keyword Succeeds    5s    1s    Kea Log Count Exceeds    DHCPDECLINE    ${declines + 1}

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Stop BNG Blaster    ${subscribers}
    # Two moves, a CP restart and a server paused: a few flows may have
    # seen a pause, none may have failed to verify (six flows per
    # dual-stack session).
    Verify Report    ${subscribers}    ${session-count}    12

An Upstream NAK Ends The Session
    [Documentation]    DH4-40, DH4-60: a non-authoritative Kea drops a
    ...    SELECTING REQUEST for an address it cannot satisfy
    ...    (DHCP4_UNKNOWN_ADDRESS_REQUESTED, found on the first runs), but
    ...    the server holding the client's lease NAKs an INIT-REBOOT for
    ...    another address (rfc2131 4.3.2; Kea's DHCP4_PACKET_NAK_0002),
    ...    which the relay delivers as a broadcast and which ends the
    ...    bound session. Last, once bngblaster has stopped, so the
    ...    ending touches no flow count.
    ${ack} =    Client Exchange    ${subscribers}    ${iface-plain}    02:00:00:00:07:05
    ${n} =    Sessions In VPP    ${up1}
    ${nak} =    Client Init Reboot    ${subscribers}    ${iface-plain}    02:00:00:00:07:05    10.1.1.199
    Reply Should Be    ${nak}    nak
    Should Be Equal    ${nak}[dst_ip]    255.255.255.255
    Wait For Log Line    ${cp}    "msg":"dhcp nak from upstream"    5s
    Wait For Sessions In VPP    ${up1}    ${n - 1}

The Circuit's Clear Releases The Relay Bindings
    [Documentation]    OS-30 (rfc8987 4.4 O-2, "all bindings on a port";
    ...    ADR 0044 point 8): on the proxied circuit, once bngblaster has
    ...    stopped, one scripted client bound and a second left at its
    ...    OFFER (an attempt in flight with the relay's transaction in
    ...    Redis); the circuit's clear ends both through the routine with
    ...    Admin Reset and releases the transaction the circuit held with
    ...    no session, the tree holds nothing on the circuit, and the
    ...    bound session leaves VPP. Last, so nothing after relies on the
    ...    circuit's sessions.
    ${ack} =    Client Exchange    ${subscribers}    ${iface-proxy}    02:00:00:00:04:02    ${opt82-proxy}
    Reply Should Be    ${ack}    ack
    Wait Until Keyword Succeeds    15s    1s    Circuit Entries Should Be    ${cp}    ac-proxy    1
    ${n} =    Sessions In VPP    ${up1}
    # The OFFER answers within the transaction's 10 s life, and the
    # clear follows at once.
    ${offer} =    Client Discover    ${subscribers}    ${iface-proxy}    02:00:00:00:04:03    ${opt82-proxy}
    Reply Should Be    ${offer}    offer
    ${out} =    Invoke Action    ${cp}    /access/circuits/circuit[id=ac-proxy]/clear-sessions    {"message": "lab clear"}
    Should Be Equal As Integers    ${out}[sessions-ended]    2
    Should Be True    ${out}[bindings-released] >= 1    no relay binding released: ${out}
    Log Line Present    ${cp}    "msg":"circuit cleared by the operator"    "circuit":"ac-proxy"
    Wait Until Keyword Succeeds    15s    1s    Circuit Entries Should Be    ${cp}    ac-proxy    0
    Wait For Sessions In VPP    ${up1}    ${n - 1}

The CLI's Circuit Clear Ends Its Sessions
    [Documentation]    OS-37 (ADR 0044 point 10): `osvbng clear circuit
    ...    ac-proxy` in the CP image is the same action over the same
    ...    RPC: with one scripted client bound again it answers one
    ...    session ended, the tree holds nothing on the circuit and the
    ...    session leaves VPP.
    ${ack} =    Client Exchange    ${subscribers}    ${iface-proxy}    02:00:00:00:04:04    ${opt82-proxy}
    Reply Should Be    ${ack}    ack
    Wait Until Keyword Succeeds    15s    1s    Circuit Entries Should Be    ${cp}    ac-proxy    1
    ${n} =    Sessions In VPP    ${up1}
    ${out} =    CLI Action    ${cp}    clear    circuit    ac-proxy
    Should Be Equal    ${out}[sessions-ended]    1
    Wait Until Keyword Succeeds    15s    1s    Circuit Entries Should Be    ${cp}    ac-proxy    0
    Wait For Sessions In VPP    ${up1}    ${n - 1}

# --- DHCPv6 inside a PPPoE session (ADR 0106, research/ppp-dhcpv6-relay.md) ---

DHCPv6 Inside A PPPoE Session Is Relayed To Kea And Its Reply Binds The Session
    [Documentation]    PPR-1, PPR-2, PPR-4, PPR-5 (rfc9915 19.1.1, 19.2;
    ...    rfc6939 5; TR-187 R-41): two PPPoE sessions authenticate
    ...    against the local user and open IPv6CP; the one on VLAN 800 is
    ...    under a RELAY pppoe profile, the one on VLAN 850 under PROXY.
    ...    Each holds a prefix Kea delegated, the
    ...    member routes both, and every flow of both sessions is
    ...    verified both ways, the delegated prefix's included. Kea's
    ...    lease for the relayed session records our level: hop 0, the
    ...    gateway as the link-address, the circuit as the Interface-Id,
    ...    the PPPoE client's MAC as option 79, our Remote-ID and our
    ...    Subscriber-ID from the circuit and its tag, and the peer's
    ...    link-local as the peer-address.
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    ${forwards-before} =    Counter Of    ${cp}    /subscriber-management/pppoe/statistics/state/counters    dhcpv6-relay-forwards
    ${relayed-before} =    Counter Of    ${cp}    /subscriber-management/pppoe/statistics/state/counters    dhcpv6-relayed-replies
    Start BNG Blaster In Background    ${subscribers}    /config/config-pppoe.json
    Wait For Sessions Established    ${subscribers}    2
    Wait For PPPoE Sessions In VPP    ${up1}    2
    Wait For Traffic Flowing    ${subscribers}    2    flows=6
    FOR    ${id}    IN    1    2
        ${pd} =    Session Info Field    ${subscribers}    ${id}    ipv6-delegated-prefix
        Should Start With    ${pd}    2001:db8:1    session ${id}'s prefix ${pd} is not Kea's
    END
    ${line} =    Last Log Line    ${cp}    "msg":"dhcpv6 over ppp relayed reply"    "mode":"RELAY"
    Should Contain    ${line}    "key":"ac-ppp-relay/    no relayed Reply bound the session of ac-ppp-relay: ${line}
    # bngblaster's PPPoE client asks for a delegated prefix alone: the
    # lease read is the prefix's. tests/46 relays an IA_NA beside it.
    ${pd} =    Get Regexp Matches    ${line}    "prefix":"(2001:db8:1[0-9a-f:]+/56)"    1
    Should Not Be Empty    ${pd}    the relayed Reply delegated no prefix: ${line}
    ${pd-address} =    Evaluate    "${pd}[0]".split("/")[0]
    ${lease} =    Kea6 Lease    ${pd-address}
    ${upper} =    Convert To Upper Case    ${lease}
    Should Contain    ${lease}    "link": "2001:db8:1::1"    Kea's lease lacks our link-address: ${lease}
    Should Contain    ${lease}    "hop": 0    Kea's lease lacks hop 0: ${lease}
    Should Contain    ${lease}    "peer": "fe80:    Kea's lease lacks the peer's link-local as peer-address: ${lease}
    ${interface-id} =    Evaluate    "0012%04X" % len("ac-ppp-relay") + "ac-ppp-relay".encode().hex().upper()
    ${subscriber-id} =    Evaluate    "0026%04X" % len("ac-ppp-relay:800") + "ac-ppp-relay:800".encode().hex().upper()
    Should Contain    ${upper}    ${interface-id}    Kea's lease lacks the circuit as Interface-Id: ${lease}
    Should Contain    ${upper}    ${hex6-option79}    Kea's lease lacks the Client Link-Layer Address option: ${lease}
    Should Contain    ${upper}    00250015000103A7    Kea's lease lacks our Remote-ID: ${lease}
    Should Contain    ${upper}    ${subscriber-id}    Kea's lease lacks our Subscriber-ID: ${lease}
    ${line} =    Last Log Line    ${cp}    "msg":"dhcpv6 over ppp relayed reply"    "mode":"PROXY"
    Should Contain    ${line}    "key":"ac-ppp-proxy/    no proxied Reply bound the session of ac-ppp-proxy: ${line}
    Should Match Regexp    ${line}    "prefix":"2001:db8:1[0-9a-f:]+/56"    the proxied Reply delegated no prefix of Kea's: ${line}
    ${forwards} =    Counter Of    ${cp}    /subscriber-management/pppoe/statistics/state/counters    dhcpv6-relay-forwards
    ${relayed} =    Counter Of    ${cp}    /subscriber-management/pppoe/statistics/state/counters    dhcpv6-relayed-replies
    Should Be True    ${forwards} - ${forwards-before} >= 8    each Solicit and Request of both sessions goes to both servers (${forwards} forwards)
    Should Be True    ${relayed} - ${relayed-before} >= 2    the two sessions' Replies were not Kea's delivered into the sessions (${relayed})

A Proxied PPPoE Session's Renewal Is Answered From The Record
    [Documentation]    PPR-8 (ADR 0040 point 10): the proxied session
    ...    holds the client lease of 60 s with T1 at 15 s against Kea's
    ...    180 s, so its client renews well before Kea's renew timer of
    ...    60 s: that Renew is answered by the control plane from the
    ...    lease record, no RENEW of the session reaches either Kea, and
    ...    the session and its flows stand.
    [Tags]    slow
    ${before} =    Counter Of    ${cp}    /subscriber-management/pppoe/statistics/state/counters    dhcpv6-proxy-answered-locally
    Wait Until Keyword Succeeds    40s    2s    PPPoE Proxy Has Answered Locally    ${before}
    Sessions Established Should Be    ${subscribers}    2
    Verify No Session Flaps    ${subscribers}
    [Teardown]    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}

A pppd Client Is Given An Address Over The Relayed PPPoE Session And Renews And Releases It By Unicast
    [Documentation]    PPR-1, PPR-4 and ADR 0145 (rfc9915 16, 19.1.1,
    ...    19.2; rfc8415 18.2.4, 18.2.7, 21.12): pppd opens a PPPoE
    ...    session on the relayed circuit and dhcp6c asks over it for
    ...    an address and a prefix, which BNG Blaster's PPPoE client
    ...    does not. The Reply binds both on the session, the member
    ...    routes them, and the address reaches the core. The client
    ...    then renews and releases the address as one that honours the
    ...    Server Unicast option does: from the leased address to the
    ...    server's own, inside the session. The relay forwards both,
    ...    the server logs them, and the Release takes the address off
    ...    the session at once. dhcp6c holds port 546, so the Replies
    ...    are its to receive and are read here from the relay.
    [Setup]    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Docker Exec Should Succeed    ${pppclient}    pppd call relay updetach
    Wait Until Keyword Succeeds    20s    500ms    PPPoE Client Has A Link-Local
    ${replies} =    Count Log Lines    ${cp}    dhcpv6 over ppp relayed reply
    Start dhcp6c    ${pppclient}
    ${address} =    Wait Until Keyword Succeeds    20s    500ms    PPPoE Client's Leased Address
    ${line} =    Last Log Line    ${cp}    "msg":"dhcpv6 over ppp relayed reply"    "key":"ac-ppp-relay/02:00:00:00:08:99"
    Should Contain    ${line}    "ipv6":"${address}"    the relayed Reply did not bind the client's address: ${line}
    Should Match Regexp    ${line}    "prefix":"2001:db8:1[0-9a-f:]+/56"    the relayed Reply delegated no prefix: ${line}
    ${upstream} =    Get Regexp Matches    ${line}    "upstream":"([0-9a-f]+)"    1
    ${server} =    Set Variable If    "${upstream}[0]" == "${kea1-duid}"    ${kea1-ip6}    ${kea2-ip6}
    Member Routes The Address    ${up1}    ${address}
    Docker Exec Should Succeed    ${pppclient}    ip -6 route replace default dev ppp0
    Docker Exec Should Succeed    ${pppclient}    ping -6 -c 3 -W 1 -I ${address} ${server}
    ${renews} =    Kea6 Log Count    RENEW
    ${releases} =    Kea6 Log Count    RELEASE
    ${replies} =    Count Log Lines    ${cp}    dhcpv6 over ppp relayed reply
    Docker Exec Should Succeed    ${pppclient}
    ...    python3 /lib/dhcp6-unicast.py --iface ppp0 --duid-file /var/lib/dhcpv6/dhcp6c_duid --server ${server} --server-duid ${upstream}[0] renew --na-addr ${address}
    Wait Until Keyword Succeeds    5s    200ms    Kea6 Log Count Exceeds    RENEW    ${renews}
    Wait For New Log Line    ${cp}    dhcpv6 over ppp relayed reply    ${replies}    5s
    Member Routes The Address    ${up1}    ${address}
    Docker Exec Should Succeed    ${pppclient}
    ...    python3 /lib/dhcp6-unicast.py --iface ppp0 --duid-file /var/lib/dhcpv6/dhcp6c_duid --server ${server} --server-duid ${upstream}[0] release --na-addr ${address}
    Wait Until Keyword Succeeds    5s    200ms    Kea6 Log Count Exceeds    RELEASE    ${releases}
    Wait Until Keyword Succeeds    5s    200ms    Member Does Not Route The Address    ${up1}    ${address}
    [Teardown]    Stop The PPPoE Client

*** Keywords ***
PPPoE Proxy Has Answered Locally
    [Arguments]    ${before}
    ${now} =    Counter Of    ${cp}    /subscriber-management/pppoe/statistics/state/counters    dhcpv6-proxy-answered-locally
    Should Be True    ${now} > ${before}    no proxied renewal of a PPPoE session was answered from the record


PPPoE Client Has A Link-Local
    ${ll} =    pppd IPv6 Addresses    ${pppclient}    ppp0    link
    Should Not Be Empty    ${ll}    IPv6CP has not opened in ${pppclient}

PPPoE Client's Leased Address
    [Documentation]    The address dhcp6c put on the pppd interface: the
    ...    /128 of its IA_NA, not what the kernel made from the Router
    ...    Advertisement's prefix.
    ${rc}    ${out} =    Docker Exec    ${pppclient}    ip -6 -o addr show dev ppp0 scope global
    ${leased} =    Get Regexp Matches    ${out}    inet6 ([0-9a-f:]+)/128    1
    Should Not Be Empty    ${leased}    dhcp6c holds no address on ppp0 yet: ${out}
    RETURN    ${leased}[0]

Member Routes The Address
    [Arguments]    ${up}    ${address}
    ${out} =    Execute VPP Command    ${up}    show ip6 fib ${address}/128
    Should Contain    ${out}    ${address}/128    ${up} has no route for ${address}

Member Does Not Route The Address
    [Arguments]    ${up}    ${address}
    ${out} =    Execute VPP Command    ${up}    show ip6 fib ${address}/128
    Should Not Contain    ${out}    ${address}/128    ${up} still routes ${address}

Stop The PPPoE Client
    Run Keyword And Ignore Error    Kill dhcp6c    ${pppclient}
    Run Keyword And Ignore Error    Docker Exec    ${pppclient}    pkill -TERM -x pppd

IPoE Client Should Be Programmed
    [Documentation]    The member holds a session for the client's MAC.
    [Arguments]    ${up}    ${mac}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    Should Contain    ${out}    client ${mac}    ${up} holds no session for ${mac}

IPoE Client Should Not Be Programmed
    [Arguments]    ${up}    ${mac}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    Should Not Contain    ${out}    client ${mac}    ${up} still holds a session for ${mac}

Circuit Entries Should Be
    [Documentation]    How many entries of the subscribers tree name the
    ...    circuit, ADMITTING ones included.
    [Arguments]    ${cp}    ${circuit}    ${expected}
    ${state} =    State Container    ${cp}    /subscriber-management/subscribers
    ${entries} =    Evaluate    [e for e in ($state.get('subscriber', []) if isinstance($state, dict) else []) if e['state'].get('circuit') == '${circuit}']
    Length Should Be    ${entries}    ${expected}    entries on ${circuit}: ${entries}

Scripted Proxy Lease Is Bound
    [Documentation]    The scripted proxied client's lease is capped at
    ...    60 s and the switchover cases between its last renewal and
    ...    the cases that use it can outlast it (about 80 s on a loaded
    ...    box, 2026-10-28), when the CP rightly ends the session. A case
    ...    that needs the binding renews it, or takes a new one when it
    ...    has already run out.
    ${renewed} =    Run Keyword And Return Status    Proxied Renewal Is Acked From The Record
    IF    not ${renewed}
        ${ack} =    Client Exchange    ${subscribers}    ${iface-proxy}    ${mac-proxy}    ${opt82-proxy}
        Should Be Equal    ${ack}[server_id]    ${gateway}
        Set Suite Variable    ${scripted-proxy-address}    ${ack}[yiaddr]
        # A reply unicast to ciaddr (an INFORM's ACK, rfc2131 4.3.5)
        # needs the session programmed; the ACK above does not.
        Wait Until Keyword Succeeds    15s    1s    Address Is Programmed    ${up1}    ${ack}[yiaddr]
    END

Address Is Programmed
    [Arguments]    ${up}    ${address}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    Should Match Regexp    ${out}    (?m)\\b${address}\\b    ${address} not programmed on ${up}

Proxied Renewal Is Acked From The Record
    ${ack} =    DHCP Client    ${subscribers}    ${iface-proxy}    ${mac-proxy}
    ...    request --ciaddr ${scripted-proxy-address} --unicast ${virtual-mac},${gateway}    ${opt82-proxy}
    Reply Should Be    ${ack}    ack
    Should Be Equal    ${ack}[server_id]    ${gateway}
    Should Be Equal    ${ack}[yiaddr]    ${scripted-proxy-address}

Proxied IPv6 Renewal Is Answered From The Record
    ${reply} =    Client Renew    ${subscribers}    ${iface-proxy6}    ${mac-proxy6}    ${our-duid}    --na-addr ${scripted-proxy-address6} --no-pd
    Reply6 Should Be    ${reply}    reply
    Should Be Equal    ${reply}[server_id]    ${our-duid}
    ${address} =    IA NA Address    ${reply}
    Should Be Equal    ${address}    ${scripted-proxy-address6}
    Should Be True    ${reply}[ia_na][0][addresses][0][valid] > 0    the renewal after the restart retired the address: ${reply}

Exchange Held Across A Move
    [Documentation]    One message of the held client, forwarded through
    ...    ${from} to servers that are paused, the group moved to ${to}
    ...    while the forward waits, the servers resumed; returns what
    ...    the client heard. The client waits 25 s and sends once. The
    ...    forward is the CP's "dhcpv6 relayed" line for the circuit
    ...    (only this client speaks DHCPv6 on ac-plain while it runs);
    ...    the reply's path is the CP's punt lines from an uplink (no
    ...    circuit), which after the servers resume must come through
    ...    ${to} alone.
    [Arguments]    ${from}    ${to}    ${overlay}    ${command}
    ${from-name} =    Set Variable If    "${from}" == "${up1}"    up-lab-1    up-lab-2
    ${to-name} =    Set Variable If    "${to}" == "${up1}"    up-lab-1    up-lab-2
    ${to-peer} =    Set Variable If    "${to}" == "${up1}"    ${lo-up1}    ${lo-up2}
    SRG State In VPP Should Be    ${from}    active
    Run Process    docker    pause    ${kea1}
    Run Process    docker    pause    ${kea2}
    ${relayed} =    Count Log Lines    ${cp}    "msg":"dhcpv6 relayed"    "ac":"ac-plain"
    ${handle} =    Start Process
    ...    docker exec ${subscribers} python3 ${DHCP6_CLIENT} --iface ${iface-plain} --mac ${mac-held6} --timeout 25 ${command}
    ...    shell=True
    Wait Until Keyword Succeeds    5s    0.2s    Held Forward Is Sent    ${relayed}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/${overlay}
    Wait Until Keyword Succeeds    8s    0.2s    SRG State In VPP Should Be    ${to}    active
    Wait Until Keyword Succeeds    8s    0.2s    SRG State In VPP Should Be    ${from}    backup
    # The group's state moves before the core's best path does (the
    # first run of this case resumed the servers 180 ms after the
    # commit and the Advertise still arrived through the member that
    # had just stood down, which punted it, and the client was
    # answered all the same). The case is about the reply that follows
    # the advertisement, so the servers resume once the core prefers
    # the new member.
    Wait Until Keyword Succeeds    8s    0.2s    Core Best Path Should Be From    ${core}    2001:db8:1::/64    ${to-peer}
    ${old} =    Count Log Lines    ${cp}    "msg":"punt","logical_up":"${from-name}","ac":""
    ${new} =    Count Log Lines    ${cp}    "msg":"punt","logical_up":"${to-name}","ac":""
    Run Process    docker    unpause    ${kea1}
    Run Process    docker    unpause    ${kea2}
    ${result} =    Wait For Process    ${handle}    timeout=40s    on_timeout=kill
    Should Be Equal As Integers    ${result.rc}    0    the held client failed: ${result.stderr}
    Log    ${result.stdout}
    ${reply} =    Evaluate    json.loads($result.stdout)    modules=json
    ${old-after} =    Count Log Lines    ${cp}    "msg":"punt","logical_up":"${from-name}","ac":""
    ${new-after} =    Count Log Lines    ${cp}    "msg":"punt","logical_up":"${to-name}","ac":""
    Should Be Equal As Integers    ${old-after}    ${old}    a server's reply reached the CP through ${from-name} after the core left it
    Should Be True    ${new-after} > ${new}    no server's reply reached the CP through ${to-name}
    RETURN    ${reply}

Held Forward Is Sent
    [Arguments]    ${previous}
    ${count} =    Count Log Lines    ${cp}    "msg":"dhcpv6 relayed"    "ac":"ac-plain"
    Should Be True    ${count} > ${previous}    the held client's message was not forwarded

Resume Kea And Return The Group To up1
    [Documentation]    The held case's teardown: a failure between its
    ...    pause and its resume, or between its two moves, must not
    ...    leave the cases after it without a server or on up2.
    Run Process    docker    unpause    ${kea1}
    Run Process    docker    unpause    ${kea2}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait Until Keyword Succeeds    30s    0.5s    SRG State In VPP Should Be    ${up1}    active
    Wait Until Keyword Succeeds    30s    0.5s    SRG State In VPP Should Be    ${up2}    backup

Address Should Be Keas
    [Documentation]    Inside a server's pool (10.1.1.100 to .199), never
    ...    the CP's own range (.10 to .19) or RADIUS's .250.
    [Arguments]    ${address}
    ${last} =    Evaluate    int("${address}".split(".")[-1])
    Should Be True    100 <= ${last} <= 199    ${address} is not from a Kea pool

Address6 Should Be Keas
    [Documentation]    Inside a server's IPv6 pool (2001:db8:1::100 to
    ...    ::19f), never the CP's own allocation (::2 upward) or the local
    ...    user's ::250.
    [Arguments]    ${address}
    ${last} =    Evaluate    int("${address}".split(":")[-1], 16)
    Should Be True    0x100 <= ${last} <= 0x19f    ${address} is not from a Kea IPv6 pool
    Should Start With    ${address}    2001:db8:1::    ${address} is outside the group's prefix

Kea Log Count
    [Documentation]    Lines across both servers' logs, optionally only
    ...    those naming one client's hardware address: the bngblaster
    ...    sessions renew through Kea on their own schedule, so a case
    ...    counting one client's messages must not count theirs.
    [Arguments]    ${pattern}    ${mac}=${EMPTY}
    ${client} =    Set Variable If    "${mac}" != ""    [hwtype=1 ${mac}]    ${EMPTY}
    ${a} =    Count Log Lines    ${kea1}    ${pattern}    ${client}
    ${b} =    Count Log Lines    ${kea2}    ${pattern}    ${client}
    ${total} =    Evaluate    int($a) + int($b)
    RETURN    ${total}

Kea Log Count Exceeds
    [Arguments]    ${pattern}    ${previous}
    ${count} =    Kea Log Count    ${pattern}
    Should Be True    ${count} > ${previous}    no new "${pattern}" at either Kea (still ${count})

Kea6 Log Count
    [Documentation]    kea-dhcp6's packet log lines of one message type
    ...    across both servers (DHCP6_PACKET_RECEIVED names the type),
    ...    optionally only one client's, by the DUID-LL the scripted
    ...    client builds from its MAC (as Kea Log Count's mac).
    [Arguments]    ${type}    ${mac}=${EMPTY}
    ${received} =    Set Variable If    "${mac}" != ""    DHCP6_PACKET_RECEIVED duid=[00:03:00:01:${mac}]    DHCP6_PACKET_RECEIVED
    ${a} =    Count Log Lines    ${kea1}    ${received}    ${type}
    ${b} =    Count Log Lines    ${kea2}    ${received}    ${type}
    ${total} =    Evaluate    int($a) + int($b)
    RETURN    ${total}

Kea6 Log Count Exceeds
    [Arguments]    ${type}    ${previous}    ${mac}=${EMPTY}
    ${count} =    Kea6 Log Count    ${type}    ${mac}
    Should Be True    ${count} > ${previous}    no new ${type} at either kea-dhcp6 (still ${count})

Kea Lease
    [Documentation]    The lease file row for an address, from whichever
    ...    server holds it (the file's last row for the address is the
    ...    current state).
    [Arguments]    ${address}
    ${rc}    ${row} =    Run And Return Rc And Output
    ...    (docker exec ${kea1} cat ${kea-leases}; docker exec ${kea2} cat ${kea-leases}) 2>/dev/null | grep '^${address},' | tail -1
    Should Not Be Empty    ${row}    no Kea lease for ${address}
    RETURN    ${row}

Kea6 Lease
    [Documentation]    The IPv6 lease file row for an address or a
    ...    delegated prefix's address, from whichever server holds it;
    ...    its user context carries the relay-info of every level the
    ...    Relay-forward had (store-extended-info). The servers keep no
    ...    lease that ended (hold-reclaimed-time 0): Kea gives a
    ...    returning DUID and IAID its released or reclaimed lease back
    ...    and writes that row without the relay-info (alloc_engine.cc
    ...    updateLeaseData), which a case here met whenever its client
    ...    had held a lease in an earlier case.
    [Arguments]    ${address}
    ${rc}    ${row} =    Run And Return Rc And Output
    ...    (docker exec ${kea1} cat ${kea-leases6}; docker exec ${kea2} cat ${kea-leases6}) 2>/dev/null | grep -i '^${address},' | tail -1
    Should Not Be Empty    ${row}    no kea-dhcp6 lease for ${address}
    RETURN    ${row}
Deploy Relay Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Relay Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    14-dhcp-relay-proxy    ${cover-nodes}
