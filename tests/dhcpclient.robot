# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The scripted DHCPv4 client (lib/dhcp-client.py) as a
...                 second subscriber oracle beside bngblaster: one
...                 message per keyword from a kernel VLAN device in the
...                 subscribers container, the reply as a dictionary.
...                 bngblaster drives the exchange it owns (DISCOVER,
...                 REQUEST, renewal, RELEASE); this client sends the
...                 states it cannot: INIT-REBOOT, INFORM, DECLINE, option
...                 82 of the suite's choosing, and a REQUEST the suite
...                 delays (research/dhcpv4-ipoe.md, Exit).
Library             OperatingSystem
Library             String
Library             Collections
Resource            common.robot

*** Variables ***
${DHCP_CLIENT}          /lib/dhcp-client.py

*** Keywords ***
DHCP Client
    [Documentation]    Runs one client command and returns the parsed
    ...    reply; ${reply}[reply] is offer, ack, nak or None (silence).
    [Arguments]    ${container}    ${iface}    ${mac}    ${command}    ${extra}=${EMPTY}
    ${out} =    Docker Exec Should Succeed    ${container}
    ...    python3 ${DHCP_CLIENT} --iface ${iface} --mac ${mac} ${extra} ${command}
    Log    ${out}
    ${reply} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${reply}

Client Discover
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}
    ${reply} =    DHCP Client    ${container}    ${iface}    ${mac}    discover    ${extra}
    RETURN    ${reply}

Client Request Selecting
    [Documentation]    rfc2131 4.3.2 SELECTING: the server identifier of
    ...    the accepted offer and the offered address.
    [Arguments]    ${container}    ${iface}    ${mac}    ${server}    ${address}    ${extra}=${EMPTY}
    ${reply} =    DHCP Client    ${container}    ${iface}    ${mac}
    ...    request --server ${server} --requested ${address}    ${extra}
    RETURN    ${reply}

Client Init Reboot
    [Documentation]    rfc2131 4.3.2 INIT-REBOOT: requested address, no
    ...    server identifier, no ciaddr.
    [Arguments]    ${container}    ${iface}    ${mac}    ${address}    ${extra}=${EMPTY}
    ${reply} =    DHCP Client    ${container}    ${iface}    ${mac}    request --requested ${address}    ${extra}
    RETURN    ${reply}

Client Inform
    [Arguments]    ${container}    ${iface}    ${mac}    ${ciaddr}    ${extra}=${EMPTY}
    ${reply} =    DHCP Client    ${container}    ${iface}    ${mac}    inform --ciaddr ${ciaddr}    ${extra}
    RETURN    ${reply}

Client Decline
    [Arguments]    ${container}    ${iface}    ${mac}    ${server}    ${address}    ${extra}=${EMPTY}
    ${reply} =    DHCP Client    ${container}    ${iface}    ${mac}
    ...    decline --server ${server} --requested ${address}    ${extra}
    RETURN    ${reply}

Client Exchange
    [Documentation]    The full DISCOVER, OFFER, REQUEST, ACK exchange;
    ...    returns the ACK. The suite's extra flags (option 82, a
    ...    client id) ride both messages.
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}
    ${offer} =    Client Discover    ${container}    ${iface}    ${mac}    ${extra}
    Reply Should Be    ${offer}    offer
    ${ack} =    Client Request Selecting    ${container}    ${iface}    ${mac}
    ...    ${offer}[server_id]    ${offer}[yiaddr]    ${extra}
    Reply Should Be    ${ack}    ack
    Should Be Equal    ${ack}[yiaddr]    ${offer}[yiaddr]    the ACK's address differs from the OFFER's
    RETURN    ${ack}

Reply Should Be
    [Arguments]    ${reply}    ${type}
    Should Be Equal    ${reply}[reply]    ${type}    expected a ${type}, got ${reply}

Reply Should Be Silence
    [Documentation]    rfc2131's "MUST NOT respond" is a timeout here.
    [Arguments]    ${reply}
    Should Be Equal    ${reply}[reply]    ${None}    expected silence, got ${reply}

Reply Should Not Carry
    [Arguments]    ${reply}    ${code}
    Should Not Contain    ${reply}[option_codes]    ${code}    option ${code} present: ${reply}

Reply Should End With Relay Agent
    [Documentation]    rfc3046 2.2: option 82 echoed whole as the last
    ...    option of the reply (DH4-20).
    [Arguments]    ${reply}
    ${last} =    Get From List    ${reply}[option_codes]    -1
    Should Be Equal As Integers    ${last}    82    option 82 is not last: ${reply}[option_codes]
