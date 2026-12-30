# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The client states bngblaster cannot produce, sent by the scripted
client (lib/dhcp-client.py) on the 01 topology: option 82 of the
suite's choosing, INIT-REBOOT, INFORM and DECLINE
(research/dhcpv4-ipoe.md, Exit). Every assertion is the reply the
server MUST send or MUST NOT send per rfc2131 4.3.2, 4.3.3 and 4.3.5
and rfc3046 2.2, plus the CP's own log of why. One client (A) holds a
session for most of the suite; a second MAC (B) is the client the
server has no record of. The policy is LOCAL over $remote-id$, so
option 82 is what admits A (DH4-21).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../dhcpclient.robot

Suite Setup         Deploy Client Lab
Suite Teardown      Destroy Client Lab

*** Variables ***
${lab-name}         osvbng-ipoe-punt
${lab-file}         ${CURDIR}/../01-ipoe-punt/01-ipoe-punt.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${iface}            eth1.100.7
${mac-a}            02:00:00:00:07:01
${mac-b}            02:00:00:00:07:02
${gateway}          10.1.1.1
# acc1:100.7 is the access node's circuit id, DEV-82 its remote id
# (rfc3046 3.1, 3.2); DEV-82 is the local user.
${opt82}            --circuit-id acc1:100.7 --remote-id DEV-82

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuit Converges
    Wait For Audit Clean    ${cp}    up-lab-1

Option 82 Names The User And Is Echoed Last
    [Documentation]    DH4-20, DH4-21: the remote id admits the LOCAL
    ...    user; OFFER and ACK carry option 82 whole as their last
    ...    option (rfc3046 2.2), the server identifier is the gateway
    ...    (DH4-12) and the ACK installs the session.
    ${offer} =    Client Discover    ${subscribers}    ${iface}    ${mac-a}    ${opt82}
    Reply Should Be    ${offer}    offer
    Reply Should End With Relay Agent    ${offer}
    Should Be Equal    ${offer}[server_id]    ${gateway}
    ${ack} =    Client Request Selecting    ${subscribers}    ${iface}    ${mac-a}
    ...    ${offer}[server_id]    ${offer}[yiaddr]    ${opt82}
    Reply Should Be    ${ack}    ack
    Reply Should End With Relay Agent    ${ack}
    Should Be Equal    ${ack}[relay_agent]    ${offer}[relay_agent]
    Should Contain    ${ack}[relay_agent]    4445562d3832    the remote id DEV-82 is not in the echoed option
    Should Be Equal    ${ack}[yiaddr]    ${offer}[yiaddr]
    Should Be Equal As Integers    ${ack}[lease]    300
    Set Suite Variable    ${address}    ${ack}[yiaddr]
    Wait For Sessions In VPP    ${up1}    1

A Client Without The Remote Id Is Refused
    [Documentation]    v0 suite 36 on the scripted client: the same
    ...    policy, no option 82, an empty username, silence.
    ${refusals} =    Count Log Lines    ${cp}    produced an empty username
    ${reply} =    Client Discover    ${subscribers}    ${iface}    ${mac-b}
    Reply Should Be Silence    ${reply}
    Wait For New Log Line    ${cp}    produced an empty username    ${refusals}    5s

Init-Reboot With The Bound Address Is Acked
    [Documentation]    rfc2131 4.3.2 (DH4-8): a REQUEST with the
    ...    client's address in option 50 and no server identifier
    ...    verifies the record and extends it; the ACK is from the
    ...    same lease.
    ${reply} =    Client Init Reboot    ${subscribers}    ${iface}    ${mac-a}    ${address}    ${opt82}
    Reply Should Be    ${reply}    ack
    Should Be Equal    ${reply}[yiaddr]    ${address}
    Sessions In VPP Should Be    ${up1}    1

Init-Reboot With Another Address On The Subnet Is Naked
    [Documentation]    4.3.2: the client's notion of its address is
    ...    wrong, so the server NAKs (DH4-8); the NAK is broadcast
    ...    (4.1, DH4-10) and names the reason (option 56).
    ${reply} =    Client Init Reboot    ${subscribers}    ${iface}    ${mac-a}    10.1.1.77    ${opt82}
    Reply Should Be    ${reply}    nak
    Should Be Equal    ${reply}[dst_ip]    255.255.255.255
    Should Contain    ${reply}[message]    not the client's
    Reply Should Not Carry    ${reply}    ${51}

Init-Reboot Off The Subnet Is Naked
    [Documentation]    4.3.2: an address on the wrong network is NAKed
    ...    whoever the client is (DH4-8).
    ${reply} =    Client Init Reboot    ${subscribers}    ${iface}    ${mac-b}    10.9.9.9    ${opt82}
    Reply Should Be    ${reply}    nak
    Should Contain    ${reply}[message]    wrong network

Init-Reboot From A Client With No Record Is Silent
    [Documentation]    4.3.2: "the server MUST NOT reply" when it has no
    ...    record of the client and the address is on the right network
    ...    (DH4-8); the drop is counted with its reason.
    ${reply} =    Client Init Reboot    ${subscribers}    ${iface}    ${mac-b}    10.1.1.50    ${opt82}
    Reply Should Be Silence    ${reply}
    Wait For Log Line    ${cp}    "msg":"dhcpv4 message dropped"    5s    init-reboot from a client with no record

Inform From The Bound Client Is Acked Without A Lease
    [Documentation]    4.3.5 (DH4-15): the ACK goes to ciaddr with the
    ...    requested parameters and no lease time, no yiaddr; the
    ...    session is untouched.
    ${reply} =    Client Inform    ${subscribers}    ${iface}    ${mac-a}    ${address}    ${opt82}
    Reply Should Be    ${reply}    ack
    Should Be Equal    ${reply}[yiaddr]    0.0.0.0
    Should Be Equal    ${reply}[dst_ip]    ${address}
    Reply Should Not Carry    ${reply}    ${51}
    Should Be Equal    ${reply}[dns]    9.9.9.9
    Should Be Equal    ${reply}[router]    ${gateway}
    Reply Should End With Relay Agent    ${reply}
    Sessions In VPP Should Be    ${up1}    1

Inform From An Unknown Client Reaches The CP And Is Answered With Silence
    [Documentation]    A DHCPv4 client message from an address no session
    ...    binds on the circuit passes bng_ipoe's filter to the punt,
    ...    counted apart (osvbng-vpp #42: a RENEWING request and a
    ...    DHCPRELEASE come from the client's address, rfc2131 4.4.5 and
    ...    4.4.6, and only the CP can judge them). For an INFORM from a
    ...    client it does not hold, the CP's 4.3.5 rule answers nothing
    ...    and logs the drop.
    ${before} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    dhcp_no_session
    ${seen} =    Count Log Lines    ${cp}    inform from a client we do not hold
    ${reply} =    Client Inform    ${subscribers}    ${iface}    ${mac-b}    10.1.1.50    ${opt82}
    Reply Should Be Silence    ${reply}
    ${after} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    dhcp_no_session
    Should Be True    ${after} > ${before}    the UP did not pass the INFORM to the punt (${before} before, ${after} after)
    Wait For New Log Line    ${cp}    inform from a client we do not hold    ${seen}    5s

A Client Message With A Wrong UDP Checksum Is Dropped And Counted
    [Documentation]    rfc768 (RLS-4): bng_ipoe hands a DHCPv4 client
    ...    message to the punt itself, past ip4-local, so it checks
    ...    the UDP checksum ip4-local would have. The same INFORM with
    ...    a checksum that is not its own is dropped there, counted,
    ...    and never reaches the control plane.
    ${before} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    dhcp_bad
    ${seen} =    Count Log Lines    ${cp}    inform from a client we do not hold
    ${reply} =    Client Inform    ${subscribers}    ${iface}    ${mac-b}    10.1.1.50    ${opt82} --bad-udp-checksum
    Reply Should Be Silence    ${reply}
    ${after} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    dhcp_bad
    Should Be True    ${after} > ${before}    the UP did not count the wrong checksum (${before} before, ${after} after)
    ${now} =    Count Log Lines    ${cp}    inform from a client we do not hold
    Should Be Equal As Integers    ${now}    ${seen}    the INFORM with a wrong checksum reached the control plane

A Decline Of An Address That Is Not The Client's Changes Nothing
    [Documentation]    4.3.3, 4.4.1 Table 5 (DH4-13, #1048): a DECLINE is
    ...    about the address the client was given. One that names
    ...    another address of the pool, or the client's own address and
    ...    another server, is dropped with its reason: nothing is
    ...    withheld, so a client cannot empty a pool, and the session
    ...    stays.
    ${reply} =    Client Decline    ${subscribers}    ${iface}    ${mac-a}    ${gateway}    10.1.1.50    ${opt82}
    Reply Should Be Silence    ${reply}
    Wait For Log Line    ${cp}    decline of an address that is not the client's    5s
    ${reply} =    Client Decline    ${subscribers}    ${iface}    ${mac-a}    192.0.2.9    ${address}    ${opt82}
    Reply Should Be Silence    ${reply}
    Wait For Log Line    ${cp}    decline names server 192.0.2.9    5s
    ${withheld} =    Count Log Lines    ${cp}    address declined by subscriber, withheld
    Should Be Equal As Integers    ${withheld}    0    a decline that was not about the client's lease was acted on
    Wait For Sessions In VPP    ${up1}    1

Decline Withholds The Address And Ends The Session
    [Documentation]    4.3.3 (DH4-13): the client found its address in
    ...    use; the server answers nothing, warns the operator, ends
    ...    the session through the one routine, and the client's next
    ...    DISCOVER is offered a different address for the hold.
    ${reply} =    Client Decline    ${subscribers}    ${iface}    ${mac-a}    ${gateway}    ${address}    ${opt82}
    Reply Should Be Silence    ${reply}
    Wait For Log Line    ${cp}    address declined by subscriber, withheld    5s
    Wait For Sessions Gone From VPP    ${up1}
    ${offer} =    Client Discover    ${subscribers}    ${iface}    ${mac-a}    ${opt82}
    Reply Should Be    ${offer}    offer
    Should Not Be Equal    ${offer}[yiaddr]    ${address}    the declined address was offered again
    ${ack} =    Client Request Selecting    ${subscribers}    ${iface}    ${mac-a}
    ...    ${offer}[server_id]    ${offer}[yiaddr]    ${opt82}
    Reply Should Be    ${ack}    ack
    Wait For Sessions In VPP    ${up1}    1

*** Keywords ***
Deploy Client Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Client Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    06-dhcpv4-client    ${cover-nodes}
