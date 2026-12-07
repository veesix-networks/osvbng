# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The scripted DHCPv6 client (lib/dhcp6-client.py) as a
...                 second subscriber oracle beside bngblaster: one
...                 message per keyword from a kernel VLAN device in the
...                 subscribers container, the reply as a dictionary.
...                 bngblaster drives the exchange it owns (Solicit,
...                 Request, Renew, Release); this client sends the
...                 states it cannot: Rapid Commit on and off, Confirm,
...                 Rebind, Decline, Information-request, a second IAID,
...                 a foreign Server Identifier, a unicast Solicit
...                 (design/dhcpv6-ipoe.md, "The scripted DHCPv6
...                 client").
Library             OperatingSystem
Library             String
Library             Collections
Resource            common.robot

*** Variables ***
${DHCP6_CLIENT}         /lib/dhcp6-client.py

*** Keywords ***
DHCP6 Client
    [Documentation]    Runs one client command and returns the parsed
    ...    reply; ${reply}[reply] is advertise, reply or None (silence).
    ...    ${extra} holds the command's own flags (after it), ${pre} the
    ...    client's (before it).
    [Arguments]    ${container}    ${iface}    ${mac}    ${command}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${out} =    Docker Exec Should Succeed    ${container}
    ...    python3 ${DHCP6_CLIENT} --iface ${iface} --mac ${mac} ${pre} ${command} ${extra}
    Log    ${out}
    ${reply} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${reply}

Client Solicit
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    solicit    ${extra}    ${pre}
    RETURN    ${reply}

Client Request
    [Documentation]    rfc9915 18.2.2: the Server Identifier of the
    ...    accepted Advertise and the IAs it offered.
    [Arguments]    ${container}    ${iface}    ${mac}    ${server}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    request    --server ${server} ${extra}    ${pre}
    RETURN    ${reply}

Client Renew
    [Arguments]    ${container}    ${iface}    ${mac}    ${server}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    renew    --server ${server} ${extra}    ${pre}
    RETURN    ${reply}

Client Rebind
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    rebind    ${extra}    ${pre}
    RETURN    ${reply}

Client Confirm
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    confirm    ${extra}    ${pre}
    RETURN    ${reply}

Client Decline
    [Arguments]    ${container}    ${iface}    ${mac}    ${server}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    decline    --server ${server} ${extra}    ${pre}
    RETURN    ${reply}

Client Release
    [Arguments]    ${container}    ${iface}    ${mac}    ${server}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    release    --server ${server} ${extra}    ${pre}
    RETURN    ${reply}

Client Information Request
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    DHCP6 Client    ${container}    ${iface}    ${mac}    info-request    ${extra}    ${pre}
    RETURN    ${reply}

Client Rapid Exchange
    [Documentation]    A Solicit with Rapid Commit answered by a Reply
    ...    with both IAs assigned; returns the Reply.
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${reply} =    Client Solicit    ${container}    ${iface}    ${mac}    --rapid-commit ${extra}    ${pre}
    Reply6 Should Be    ${reply}    reply
    Should Be True    ${reply}.get("rapid_commit")    the Reply to a Solicit carries no Rapid Commit option (rfc9915 21.14): ${reply}
    RETURN    ${reply}

Client Four-Message Exchange
    [Documentation]    rfc9915 18.2.1, 18.2.2: a Solicit answered by an
    ...    Advertise, then a Request naming the advertised server and
    ...    IAs answered by a Reply; the way a relayed exchange runs when
    ...    the upstream has no Rapid Commit. Returns the Reply; the
    ...    suite's extra and pre flags ride both messages.
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${adv} =    Client Solicit    ${container}    ${iface}    ${mac}    ${extra}    ${pre}
    Reply6 Should Be    ${adv}    advertise
    ${ias} =    Advertised IAs    ${adv}
    ${reply} =    Client Request    ${container}    ${iface}    ${mac}    ${adv}[server_id]    ${ias} ${extra}    ${pre}
    Reply6 Should Be    ${reply}    reply
    RETURN    ${reply}

Advertised IAs
    [Documentation]    The request flags naming what an Advertise
    ...    offered: the IA_NA address and the IA_PD prefix, each when
    ...    present (an IA carrying a status alone names nothing and the
    ...    Request asks for that IA no more).
    [Arguments]    ${adv}
    ${flags} =    Set Variable    ${EMPTY}
    ${na} =    Evaluate    [a["address"] for ia in $adv.get("ia_na", []) for a in ia["addresses"]]
    ${pd} =    Evaluate    [p["prefix"] for ia in $adv.get("ia_pd", []) for p in ia["prefixes"]]
    IF    ${na}
        ${flags} =    Set Variable    ${flags} --na-addr ${na}[0]
    ELSE
        ${flags} =    Set Variable    ${flags} --no-na
    END
    IF    ${pd}
        ${flags} =    Set Variable    ${flags} --pd-prefix ${pd}[0]
    ELSE
        ${flags} =    Set Variable    ${flags} --no-pd
    END
    RETURN    ${flags}

Relay Level
    [Documentation]    One level of the Relay-reply the client got back
    ...    through its LDRA wrapper, outermost first (rfc9915 19.3).
    [Arguments]    ${reply}    ${index}=0
    Should Contain    ${reply}    relay    the reply came bare, not as a Relay-reply: ${reply}
    ${level} =    Get From List    ${reply}[relay]    ${index}
    RETURN    ${level}

Reply6 Should Be
    [Arguments]    ${reply}    ${type}
    Should Be Equal    ${reply}[reply]    ${type}    expected a ${type}, got ${reply}

Reply6 Should Be Silence
    [Documentation]    rfc9915's "MUST discard" and "MUST NOT send a
    ...    Reply" are a timeout here.
    [Arguments]    ${reply}
    Should Be Equal    ${reply}[reply]    ${None}    expected silence, got ${reply}

IA NA Address
    [Documentation]    The first IA_NA's first address, or fails with the
    ...    IA's status.
    [Arguments]    ${reply}
    ${ia} =    Get From List    ${reply}[ia_na]    0
    Should Not Be Empty    ${ia}[addresses]    IA_NA carries no address: ${ia}
    RETURN    ${ia}[addresses][0][address]

IA PD Prefix
    [Arguments]    ${reply}
    ${ia} =    Get From List    ${reply}[ia_pd]    0
    Should Not Be Empty    ${ia}[prefixes]    IA_PD carries no prefix: ${ia}
    RETURN    ${ia}[prefixes][0][prefix]

IA NA Status Should Be
    [Documentation]    The status inside the n-th IA_NA (rfc9915 21.13:
    ...    absent means Success).
    [Arguments]    ${reply}    ${status}    ${index}=0
    ${ia} =    Get From List    ${reply}[ia_na]    ${index}
    ${got} =    Evaluate    $ia.get("status", "Success")
    Should Be Equal    ${got}    ${status}    IA_NA status ${got}, want ${status}: ${ia}

IA PD Status Should Be
    [Arguments]    ${reply}    ${status}    ${index}=0
    ${ia} =    Get From List    ${reply}[ia_pd]    ${index}
    ${got} =    Evaluate    $ia.get("status", "Success")
    Should Be Equal    ${got}    ${status}    IA_PD status ${got}, want ${status}: ${ia}

Top Status Should Be
    [Arguments]    ${reply}    ${status}
    ${got} =    Evaluate    $reply.get("status", "Success")
    Should Be Equal    ${got}    ${status}    status ${got}, want ${status}: ${reply}
