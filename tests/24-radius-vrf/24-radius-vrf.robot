# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 29-radius-vrf on the CUPS pair (research/radius-vrf.md Exit; the
Decisions of 2026-11-11): FreeRADIUS is reachable only through a
management VRF. The suite's setup makes the VRF device `mgmt` (table
100) in the CP container's own network namespace and enslaves the
dedicated link to it, the lab's stand-in for the vrf CNI plugin of a
Multus attachment (RVRF-7); the link's connected route moves to the
VRF's table and the default table holds no path to the server
(RVRF-5). The server's `bind-interface mgmt` binds the CP's socket to
the device before its source address (RVRF-1, RVRF-8), which ss shows
as `10.99.0.2%mgmt`; the dynamic authorization listener is bound the
same way (RVRF-4). The IPoE subscriber is admitted dual stack through
the VRF, FreeRADIUS sees the Access-Request from the VRF's address, the
accounting Start reaches it, a Disconnect from the server through the
VRF ends the session; then the negative control: the leaf deleted by a
gNMI Set makes the server unreachable (the VRF's own address cannot
even be bound outside it) and the admission is refused by name, and
the leaf restored admits again (RVRF-9, RVRF-10).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot

Suite Setup         Deploy RADIUS VRF Lab
Suite Teardown      Destroy RADIUS VRF Lab

*** Variables ***
${lab-name}         osvbng-radius-vrf
${lab-file}         ${CURDIR}/24-radius-vrf.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${vrf}              mgmt
${vrf-table}        100
${radius-server}    10.99.0.10
${radius-source}    10.99.0.2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/${radius-source}/detail-*
${das}              ${radius-source}:3799
${coa-secret}       coasecret
${server-path}      /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=${radius-server}]

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

The Management VRF Holds The Server's Link
    [Documentation]    RVRF-7 (vrf.rst iproute2 1 and 3): the platform
    ...    made the VRF device with its table in the CP's own namespace
    ...    and enslaved the link to it before the CP binds anything.
    ${out} =    Netns Exec Should Succeed    ${cp}    ip -d link show ${vrf}
    Should Contain    ${out}    vrf table ${vrf-table}    ${vrf} is not a VRF device of table ${vrf-table}: ${out}
    ${out} =    Netns Exec Should Succeed    ${cp}    ip link show eth1
    Should Contain    ${out}    master ${vrf}    the server's link is not enslaved to ${vrf}: ${out}

The Default Table Has No Route To The Server
    [Documentation]    RVRF-5 (vrf.rst Setup 4): the enslavement moved
    ...    the connected route into the VRF's table; the default table
    ...    cannot reach the server, so only a bound socket can.
    ${main} =    Netns Exec Should Succeed    ${cp}    ip route show table main 10.99.0.0/24
    Should Be Empty    ${main}    the default table reaches the server: ${main}
    ${vrf-route} =    Netns Exec Should Succeed    ${cp}    ip route show table ${vrf-table} 10.99.0.0/24
    Should Contain    ${vrf-route}    dev eth1    the VRF's table lacks the link's route: ${vrf-route}

Configuration Commits Over gNMI
    [Documentation]    The server with bind-interface mgmt and
    ...    source-address 10.99.0.2, the dynamic authorization listener
    ...    on 10.99.0.2 bound to mgmt; the shape of the device name is
    ...    the schema's (RVRF-3).
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

The Dynamic Authorization Listener Is Bound To The VRF
    [Documentation]    RVRF-4 (vrf.rst Applications): the listener's
    ...    socket shows the device suffix ss prints for SO_BINDTODEVICE,
    ...    on its address and port, before any client sends.
    Wait Until Keyword Succeeds    20s    1s
    ...    Socket Should Be Bound    ${radius-source}%${vrf}:3799

DEV-1 Is Admitted Through The VRF
    [Documentation]    RVRF-1, RVRF-2: the Access-Request leaves by the
    ...    VRF's table and the Accept arrives through the VRF to the
    ...    bound socket; the subscriber is admitted dual stack with the
    ...    RADIUS pool's address and nothing was rejected.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"radius access accepted"    30s    "username":"DEV-1"
    Wait For Sessions Established    ${subscribers}    1
    Wait For Sessions In VPP    ${up1}    1    prefix=10.1.2
    Wait For IPv6 Sessions In VPP    ${up1}    1
    ${rejects} =    Count Log Lines    ${cp}    "msg":"radius access rejected"
    Should Be Equal As Integers    ${rejects}    0    ${rejects} rejects through the VRF

The Server's Socket Is Bound To The VRF
    [Documentation]    RVRF-1, RVRF-8: the socket to the server shows the
    ...    VRF's address with the device suffix, the user-space proof
    ...    the option was set before the address bind (v0 29's
    ...    assertion kept).
    Socket Should Be Bound    ${radius-source}%${vrf}:

FreeRADIUS Saw The Request From The VRF's Address
    [Documentation]    RVRF-8 (rfc2865 sec 3): the server keyed the
    ...    secret on the VRF's address, which is the request's source
    ...    and its NAS-IP-Address, and answered with an Accept.
    Log Line Present    ${freeradius}    Received Access-Request    from ${radius-source}:
    Log Line Present    ${freeradius}    Received Access-Request    to ${radius-server}:1812
    Log Line Present    ${freeradius}    NAS-IP-Address = ${radius-source}
    Log Line Present    ${freeradius}    Sent Access-Accept

The Server's Counters Count The Admission
    [Documentation]    OS-38: one Access-Request and its Accept, no
    ...    socket error (the binding was made) and no dead-since.
    ${server} =    Server State    ${cp}    g1    ${radius-server}
    Should Be Equal    ${server}[bind-interface]    ${vrf}
    Dictionary Should Not Contain Key    ${server}    dead-since    the server is dead: ${server}
    Should Be Equal As Integers    ${server}[counters][access-requests]    1    ${server}[counters]
    Should Be Equal As Integers    ${server}[counters][access-accepts]    1    ${server}[counters]
    Dictionary Should Not Contain Key    ${server}[counters]    socket-errors    ${server}[counters]

The Accounting Start Reaches The Server Through The VRF
    [Documentation]    RAD-41 to RAD-43 through the same socket: the
    ...    Start is written under the VRF's address in the server's
    ...    detail directory and acknowledged.
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Start
    Radius Detail Should Have    ${freeradius}    NAS-IP-Address = ${radius-source}
    Wait For Log Line    ${cp}    "msg":"radius accounting acknowledged"    30s    "kind":"Start"

A Disconnect Through The VRF Ends The Session
    [Documentation]    RVRF-4, DA-1 (rfc5176 2.1): the server's
    ...    Disconnect-Request arrives in the VRF, reaches the bound
    ...    listener, is ACKed through it, and the session ends with
    ...    Admin-Reset.
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Length Should Be    ${ids}    1
    ${state} =    Subscriber State    ${cp}    ${ids}[0]
    ${accounting} =    Subscriber Block    ${state}    accounting
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${accounting}[session-id]"
    Should Contain    ${out}    Received Disconnect-ACK
    Should Not Contain    ${out}    Error-Cause
    Wait For Sessions Gone From VPP    ${up1}    prefix=10.1.2
    Wait For Radius Detail    ${freeradius}    Acct-Terminate-Cause = Admin-Reset
    Wait For Log Line    ${cp}    "msg":"accounting stop acknowledged"    30s
    Stop BNG Blaster    ${subscribers}

Without The Binding The Server Is Unreachable And The Admission Refused
    [Documentation]    RVRF-9, RVRF-10, the negative control: the leaf
    ...    deleted by one gNMI Set is a new socket at the next send
    ...    (hitless, nothing else changed), and that socket cannot even
    ...    bind the VRF's address outside the VRF (vrf.rst Setup 4: the
    ...    local route moved with the enslavement), a socket error
    ...    counted and named; every server failing refuses the
    ...    admission (rule 8a), and FreeRADIUS sees no request.
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${refused} =    Count Log Lines    ${cp}    "msg":"dhcpv4 admission refused"
    Delete CP Config Should Succeed    ${cp}    ${server-path}/config/bind-interface
    Start BNG Blaster In Background    ${subscribers}
    Wait For New Log Line    ${cp}    "msg":"dhcpv4 admission refused"    ${refused}    30s
    Log Line Present    ${cp}    "msg":"radius socket for the server could not be opened"    cannot assign requested address
    ${server} =    Server State    ${cp}    g1    ${radius-server}
    Dictionary Should Not Contain Key    ${server}    bind-interface    the leaf survived its delete: ${server}
    Should Be True    ${server}[counters][socket-errors] >= 1    ${server}[counters]
    ${after} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be Equal As Integers    ${after}    ${requests}    a request reached the server without the binding
    Sessions Established Should Be    ${subscribers}    0

The Binding Restored Admits The Subscriber Again
    [Documentation]    RVRF-10: the leaf back by a merge is the bound
    ...    socket again at the next send; blaster's DHCP retry is
    ...    admitted through the VRF.
    ${accepted} =    Count Log Lines    ${cp}    "msg":"radius access accepted"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For New Log Line    ${cp}    "msg":"radius access accepted"    ${accepted}    60s
    Wait For Sessions Established    ${subscribers}    1
    Wait For Sessions In VPP    ${up1}    1    prefix=10.1.2
    Socket Should Be Bound    ${radius-source}%${vrf}:
    Stop BNG Blaster    ${subscribers}
    Wait For Sessions Gone From VPP    ${up1}    prefix=10.1.2

*** Keywords ***
Deploy RADIUS VRF Lab
    [Documentation]    After the deploy, the platform's part (RVRF-7):
    ...    the VRF device in the CP's namespace with the link enslaved
    ...    and addressed, and the server's address on its side of the
    ...    link (its image carries no iproute2, v0 29's shape).
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}
    Netns Exec Should Succeed    ${cp}
    ...    ip link add ${vrf} type vrf table ${vrf-table} && ip link set ${vrf} up && ip link set eth1 master ${vrf} && ip addr add ${radius-source}/24 dev eth1 && ip link set eth1 up
    Netns Exec Should Succeed    ${freeradius}
    ...    ip addr add ${radius-server}/24 dev eth1 && ip link set eth1 up

Socket Should Be Bound
    [Documentation]    ss prints a socket bound with SO_BINDTODEVICE as
    ...    address%device:port in its local column; read inside the
    ...    CP's namespace, its image being distroless.
    [Arguments]    ${local}
    ${out} =    Netns Exec Should Succeed    ${cp}    ss -anup
    Should Contain    ${out}    ${local}    no socket bound as ${local}: ${out}

Destroy RADIUS VRF Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    24-radius-vrf    ${cover-nodes}
