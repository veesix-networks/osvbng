# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Step 6 part 3, the LDRA (ADR 0040 point 9; rfc6221; design/dhcpv6-
ipoe.md "tests/16-dhcpv6-ldra"; v0 suite 26) on tests/14's topology:
bngblaster as an rfc6221 LDRA wraps every subscriber DHCPv6 message in
a Relay-forward (link-address ::, peer-address the client's link-local,
the Interface-Id and the Remote-Id from access-line) on three N:1
circuits, one bound to a SERVER profile served from the CP's pools,
one to a RELAY profile and one to a PROXY profile toward the two
kea-dhcp6 servers behind the core. FreeRADIUS admits by the LDRA's
Interface-Id as the circuit id. The scripted client (lib/dhcp6-client
.py --relay) shapes what bngblaster cannot: a nested chain, a hop
count at the limit, a relay sourced from a global address, a
Relay-forward on an untrusted circuit.

What this suite proves: the LDRA's Relay-forward terminated under
SERVER and nested under RELAY and PROXY, the Relay-reply toward the
LDRA link-local to link-local on 547 with the header copied and the
Interface-Id echoed, Kea seeing the LDRA's level inside ours, the
Interface-Id as the circuit-id evidence, the hop-count limit, the
untrusted drop, link-address zero for a global source, and the proxy's
local answer through the chain.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../dhcp6client.robot

Suite Setup         Deploy LDRA Lab
Suite Teardown      Destroy LDRA Lab

*** Variables ***
${lab-name}         osvbng-dhcp-relay-proxy
${lab-file}         ${CURDIR}/../14-dhcp-relay-proxy/14-dhcp-relay-proxy.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${kea1}             clab-${lab-name}-kea1
${kea2}             clab-${lab-name}-kea2
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${session-count}    3
${virtual-mac}      02:00:5e:00:01:01
# The group's link-local, the EUI-64 of the virtual MAC (ADR 0041
# point 4): the Relay-reply's source toward an LDRA (DH6-254).
${group-ll}         fe80::5eff:fe00:101
${gateway6}         2001:db8:1::1
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${kea1-ip6}         2001:db8:fe:4::2
${kea2-ip6}         2001:db8:fe:5::2
${kea1-duid}        0002000000016b656131
${kea2-duid}        0002000000016b656132
${our-duid}         0002000103a76c61622d626e67
${kea-leases6}      /var/lib/kea/kea-leases6.csv
${iface-untrusted}  eth1.600
${iface-plain}      eth1.700
${mac-untrusted}    02:00:00:00:06:01
${mac-plain}        02:00:00:00:07:01
# The LDRA's Interface-Id for VLAN 400 as Kea records it (hex of
# "acc1:400") and ours for the relayed circuit ("ac-relay").
${hex6-acc1-400}    0012000861636331 3A343030
${hex6-ac-relay}    0012000861632D72656C6179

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
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

Both Kea Servers Are Running
    FOR    ${kea}    IN    ${kea1}    ${kea2}
        Wait Until Keyword Succeeds    30s    1s
        ...    Docker Exec Should Succeed    ${kea}    pgrep -c kea-dhcp6
    END
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${core}    ping -6 -c 1 -W 1 ${kea1-ip6}
    Wait Until Keyword Succeeds    30s    1s
    ...    Docker Exec Should Succeed    ${core}    ping -6 -c 1 -W 1 ${kea2-ip6}

# --- bngblaster as the LDRA ---

LDRA Sessions Come Online Under SERVER, RELAY And PROXY
    [Documentation]    DH6-234, DH6-237, DH6-249 (rfc6221 4, 6.1; ADR
    ...    0040 point 9): every subscriber message arrives in the LDRA's
    ...    Relay-forward with link-address ::, which the server ignores
    ...    for link selection, keyed by the frame's source MAC (the
    ...    client's); the SERVER circuit's session comes from the CP's
    ...    pools (2001:db8:3::/64), the RELAY and PROXY circuits' from
    ...    Kea (2001:db8:1::/64), all three installed on both members
    ...    with their flows verified.
    # The capture lands beside the suite's log (Robot's cwd is
    # rf-run.sh's; the lab's /tmp directories are root's).
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    Set Suite Variable    ${capture}    ${out-dir}/16-ldra-bridge.txt
    ${handle} =    Start Bridge Capture    ${bridge}    ether src ${virtual-mac}    ${capture}
    Set Suite Variable    ${capture-handle}    ${handle}
    Start BNG Blaster In Background    ${subscribers}    /config/config-ldra.json
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    1    prefix=2001:db8:3
    Wait For IPv6 Sessions In VPP    ${up1}    2    prefix=2001:db8:1
    Wait For IPv6 Sessions In VPP    ${up2}    2    prefix=2001:db8:1
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=4
    ${nested} =    Count Log Lines    ${cp}    "msg":"dhcpv6 relayed"    "ldra":true
    Should Be True    ${nested} >= 4    the LDRA's chain was not nested under RELAY and PROXY (${nested} relayed lines)
    ${line} =    Last Log Line    ${cp}    "msg":"dhcpv6 reply"    "mode":"RELAY"
    ${ip} =    Get Regexp Matches    ${line}    "ipv6":"(2001:db8:1:[0-9a-f:]+)"    1
    Set Suite Variable    ${relay-address6}    ${ip}[0]

The Relay-Reply Toward The LDRA Is Link-Local To Link-Local On 547 With The Interface-Id Echoed
    [Documentation]    DH6-6, DH6-131, DH6-164, DH6-239, DH6-254, DH6-257
    ...    (rfc6221 5.2, 6.2; rfc9915 9.2, 18.3.10): on the bridge every
    ...    reply toward an LDRA session leaves the virtual MAC as a
    ...    dhcp6 relay-reply from the group's link-local to the client's
    ...    link-local, UDP 547 to 547, under SERVER, RELAY and PROXY
    ...    alike; the scripted client's own LDRA wrapper on the relayed
    ...    circuit gets its level back with hop-count 0, link-address ::
    ...    and peer-address copied and its Interface-Id echoed, the
    ...    Advertise inside under Kea's DUID.
    ${reply} =    Client Solicit    ${subscribers}    ${iface-plain}    ${mac-plain}    pre=--relay --relay-iface-id "olt 0/7"
    Reply6 Should Be    ${reply}    advertise
    Should Be Equal    ${reply}[src]    ${group-ll}
    Should Be Equal As Integers    ${reply}[src_port]    547
    Should Be Equal As Integers    ${reply}[dst_port]    547
    Should Start With    ${reply}[dst]    fe80:
    ${level} =    Relay Level    ${reply}
    Should Be Equal    ${level}[type]    relay-repl
    Should Be Equal As Integers    ${level}[hop]    0
    Should Be Equal    ${level}[link]    ::
    Should Be Equal    ${level}[peer]    ${reply}[dst]
    Should Be Equal    ${level}[interface_id]    olt 0/7
    Should Contain Any    ${reply}[server_id]    ${kea1-duid}    ${kea2-duid}    under RELAY the Server Identifier is an upstream's (the fan-out's first Advertise)
    Sleep    2s    tcpdump hands on what the bridge carried within its buffer's second, and the capture is read after it
    ${out} =    Stop Bridge Capture    ${capture-handle}    ${bridge}    ${capture}
    ${replies} =    Get Regexp Matches    ${out}    ${group-ll}\\.547 > (fe80::[0-9a-f:]+)\\.547: dhcp6 relay-repl    1
    ${n} =    Get Length    ${replies}
    Should Be True    ${n} >= ${session-count} + 1    ${n} relay-replies on the bridge for ${session-count} LDRA sessions and the scripted one
    ${bare} =    Get Regexp Matches    ${out}    ${gateway6}\\.547 > fe80::[0-9a-f:]+\\.546: dhcp6 (reply|advertise)
    Should Be Empty    ${bare}    a bare reply reached an LDRA session: ${bare}

Kea Sees The LDRA's Level Inside Ours
    [Documentation]    DH6-142, DH6-259, DH6-260 (rfc9915 19.1.2): the
    ...    relayed session's lease records two hops: ours with
    ...    link-address 2001:db8:1::1 and the Interface-Id "ac-relay",
    ...    the LDRA's with link-address :: and its Interface-Id
    ...    "acc1:400"; the client's Relay-forward is inside ours verbatim.
    ${lease} =    Kea6 Lease    ${relay-address6}
    ${upper} =    Convert To Upper Case    ${lease}
    Should Contain    ${lease}    "hop": 1    Kea's lease lacks our level at hop 1: ${lease}
    Should Contain    ${lease}    "link": "2001:db8:1::1"    Kea's lease lacks our link-address: ${lease}
    Should Contain    ${lease}    "hop": 0    Kea's lease lacks the LDRA's level: ${lease}
    Should Contain    ${lease}    "link": "::"    Kea's lease lacks the LDRA's zero link-address: ${lease}
    Should Contain    ${upper}    ${hex6-ac-relay}    Kea's lease lacks our Interface-Id: ${lease}
    ${acc} =    Remove String    ${hex6-acc1-400}    ${SPACE}
    Should Contain    ${upper}    ${acc}    Kea's lease lacks the LDRA's Interface-Id: ${lease}

The LDRA's Interface-Id Is The Circuit-Id Evidence
    [Documentation]    DH6-165, DH6-242 (rfc9915 21.18, rfc6221 5.3.2):
    ...    the innermost level's Interface-Id is the Authenticate stage's
    ...    circuit id, so the policy's $circuit-id$ names each LDRA
    ...    session by it at FreeRADIUS, one Access-Request per session.
    FOR    ${vid}    IN    300    400    500
        ${n} =    Count Log Lines    ${freeradius}    User-Name = "acc1:${vid}"
        Should Be True    ${n} >= 1    no Access-Request named acc1:${vid}
    END

# --- The scripted client's chains ---

A Nested Relay-Forward On A Trusted Circuit Is Served And The Reply Unwrapped Level By Level
    [Documentation]    DH6-93, DH6-148, DH6-265 (rfc9915 19.3): a relay
    ...    behind the LDRA's trusted port adds a level outside it
    ...    (hop-count 1); the reply comes back as a Relay-reply inside a
    ...    Relay-reply, outermost first, each level's header copied.
    ${reply} =    Client Solicit    ${subscribers}    ${iface-plain}    02:00:00:00:07:02    pre=--relay --relay-nest 1
    Reply6 Should Be    ${reply}    advertise
    ${outer} =    Relay Level    ${reply}    0
    ${inner} =    Relay Level    ${reply}    1
    Should Be Equal As Integers    ${outer}[hop]    1
    Should Be Equal    ${outer}[interface_id]    agg
    Should Be Equal As Integers    ${inner}[hop]    0
    Should Be Equal    ${inner}[interface_id]    olt 0/1
    Should Contain Any    ${reply}[server_id]    ${kea1-duid}    ${kea2-duid}

A Relay-Forward On The Untrusted Circuit Is Dropped
    [Documentation]    DH6-253, DH6-186 (rfc6221 6.1.2 as the BNG applies
    ...    it): any Relay-forward on the untrusted circuit is dropped and
    ...    counted; a bare Solicit on the same circuit is relayed.
    ${drops} =    Count Log Lines    ${cp}    dhcpv6 relay-forward dropped, untrusted circuit
    ${reply} =    Client Solicit    ${subscribers}    ${iface-untrusted}    ${mac-untrusted}    pre=--relay
    Reply6 Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    dhcpv6 relay-forward dropped, untrusted circuit    ${drops}    5s
    ${reply} =    Client Solicit    ${subscribers}    ${iface-untrusted}    ${mac-untrusted}
    Reply6 Should Be    ${reply}    advertise

A Relay-Forward At The Hop-Count Limit Is Dropped Under RELAY
    [Documentation]    DH6-141, DH6-259 (rfc9915 19.1.2, 7.6): a chain
    ...    whose hop-count is HOP_COUNT_LIMIT (8) is discarded and
    ...    counted; one below it is nested and forwarded.
    ${drops} =    Count Log Lines    ${cp}    "msg":"dhcpv6 relay dropped"    hop-count at the limit
    ${reply} =    Client Solicit    ${subscribers}    ${iface-plain}    02:00:00:00:07:03    pre=--relay --relay-hop 8
    Reply6 Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    hop-count at the limit    ${drops}    5s
    ${reply} =    Client Solicit    ${subscribers}    ${iface-plain}    02:00:00:00:07:03    pre=--relay --relay-hop 7
    Reply6 Should Be    ${reply}    advertise
    ${level} =    Relay Level    ${reply}
    Should Be Equal As Integers    ${level}[hop]    7

A Relay-Forward From A Global Source Carries Link-Address Zero At Our Level
    [Documentation]    DH6-142, DH6-260 (rfc9915 19.1.2): a Relay-forward
    ...    whose datagram source is a global address gets link-address 0
    ...    at our level, its own link-address being the server's
    ...    selector; the source must be an installed session's address
    ...    for the UP to admit it (ADR 0042 point 3), so the scripted
    ...    client first takes a relayed lease on the plain circuit and
    ...    relays from it. Kea copies the zero link-address into its
    ...    Relay-reply and answers the forward's source, so the record is
    ...    found by the datagram's destination and the Advertise comes
    ...    back through the chain to the relay's address (Kea 3 selects
    ...    the subnet by the relay source against relay.ip-addresses when
    ...    every link-address is zero, so it still grants an address).
    ${reply} =    Client Four-Message Exchange    ${subscribers}    ${iface-plain}    02:00:00:00:07:04    --no-pd
    ${address} =    IA NA Address    ${reply}
    Wait For IPv6 Sessions In VPP    ${up1}    3    prefix=2001:db8:1    pd=${False}
    ${zero} =    Count Log Lines    ${cp}    "msg":"dhcpv6 relayed"    "link_address":"::"
    ${adv} =    Client Solicit    ${subscribers}    ${iface-plain}    02:00:00:00:07:04    --no-pd    pre=--relay --relay-src ${address}
    Wait For New Log Line    ${cp}    "link_address":"::"    ${zero}    5s
    Reply6 Should Be    ${adv}    advertise
    Should Be Equal    ${adv}[dst]    ${address}
    # One level unwrapped (ours): what comes back is the LDRA's own
    # level, peer-address the client's link-local.
    ${level} =    Relay Level    ${adv}
    Should Be Equal    ${level}[link]    ::
    Should Start With    ${level}[peer]    fe80:

A Proxied LDRA Renewal Is Answered Locally As A Relay-Reply
    [Documentation]    ADR 0040 point 10 with the chain: bngblaster's
    ...    proxied LDRA session renews at the client's T1 (15 s), before
    ...    the upstream's T1 (60 s); the proxy answers from the record
    ...    as a Relay-reply under our DUID and no RENEW reaches either
    ...    Kea within the upstream's first renew timer.
    ${renews} =    Kea6 Log Count    RENEW
    ${replies} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply"    "type":"relay-reply"
    Wait For New Log Line    ${cp}    "msg":"dhcpv6 reply"    ${replies}    40s
    ${after} =    Kea6 Log Count    RENEW
    Should Be Equal As Integers    ${after}    ${renews}    a proxied LDRA renewal reached Kea before the upstream's T1

No LDRA Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    0    4

*** Keywords ***
Kea6 Log Count
    [Arguments]    ${type}
    ${a} =    Count Log Lines    ${kea1}    DHCP6_PACKET_RECEIVED    ${type}
    ${b} =    Count Log Lines    ${kea2}    DHCP6_PACKET_RECEIVED    ${type}
    ${total} =    Evaluate    int($a) + int($b)
    RETURN    ${total}

Kea6 Lease
    [Arguments]    ${address}
    ${rc}    ${row} =    Run And Return Rc And Output
    ...    (docker exec ${kea1} cat ${kea-leases6}; docker exec ${kea2} cat ${kea-leases6}) 2>/dev/null | grep -i '^${address},' | tail -1
    Should Not Be Empty    ${row}    no kea-dhcp6 lease for ${address}
    RETURN    ${row}

Deploy LDRA Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy LDRA Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Run Keyword And Ignore Error    Stop Bridge Capture    ${capture-handle}    ${bridge}    ${capture}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    16-dhcpv6-ldra    ${cover-nodes}
