# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 24-vrf-lite: a pool in an L3VRF with its own loopback gateway
and its own uplink beside the default instance. The session's instance
is its pool's and rides the entity as vrf_id
(design/subscriber-management.md, the providers section): the VRF
subscriber's host route lands in the VRF's table and nowhere else, the
default subscriber's in the default table and nowhere else, and each
session's traffic crosses its own uplink both ways. The routing half
(ADR 0038 points 5, 7 and 13): a BGP process per instance on the UP,
each peering with the FRR core's matching VRF over its own uplink; each
pool rides the one-member group and is advertised in its own instance's
process, so it is in the right RIB on the UP and on the core and absent
from the wrong one, as are the core's networks learned back.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot

Suite Setup         Deploy VRF Lab
Suite Teardown      Destroy VRF Lab

*** Variables ***
${lab-name}         osvbng-vrf-isolation
${lab-file}         ${CURDIR}/05-vrf-isolation.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${session-count}    2
${vrf}              customer-a
${default-pool}     10.1.1.0/24
${vrf-pool}         192.168.123.0/24
${default-net}      10.100.10.0/24
${vrf-net}          10.100.11.0/24

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Instances Converge
    [Documentation]    The VRF, its loopback and its uplink, and the
    ...    circuit borrowing the loopback's address all converge in
    ...    one audit: the driver binds a borrowing circuit to its
    ...    lender's tables (VPP refuses an unnumbered borrow across
    ...    tables, v0's finding).
    Wait For Audit Clean    ${cp}    up-lab-1
    ${fib} =    FIB Table    ${up1}    customer-a
    Should Contain    ${fib}    192.168.123.1/32    the VRF gateway is not in the VRF's table

# --- Routing: a BGP process per instance ---

BGP Peers In Both Instances
    [Documentation]    ADR 0038 point 7: the VRF's BGP process binds to
    ...    the Linux VRF device the driver made for it and peers over the
    ...    VRF's mirrored uplink; the core's matching VRF sees it
    ...    Established beside the default instance's session.
    Wait For Core BGP Peer Established    ${core}    10.100.0.1
    Wait For Core BGP Peer Established    ${core}    10.100.1.1    ${vrf}

Each Pool Is Advertised In Its Own Instance Only
    [Documentation]    v0 24's per-VRF cases (RT-3, point 5): the default
    ...    pool is in the core's default RIB by BGP via core0 and absent
    ...    from the VRF's; the VRF pool is in the core's VRF RIB via
    ...    core1 and absent from the default one.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    ${default-pool}    10.100.0.1
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    ${vrf-pool}    10.100.1.1    bgp    ${vrf}
    Core Route Should Be Absent    ${core}    ${vrf-pool}
    Core Route Should Be Absent    ${core}    ${default-pool}    ${vrf}

The Core's Networks Land In The Right Tables On The UP
    [Documentation]    The core redistributes each blaster network in
    ...    its own instance; the UP's kernel RIB holds each in the right
    ...    VRF alone and linux-cp mirrors each into the matching VPP
    ...    table alone (point 7: kernel table N is VPP table N).
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up1}    ${default-net}    bgp
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up1}    ${vrf-net}    bgp    ${vrf}
    UP RIB Should Not Have    ${up1}    ${vrf-net}
    UP RIB Should Not Have    ${up1}    ${default-net}    ${vrf}
    UP FIB Should Contain    ${up1}    ${default-net}
    UP FIB Should Contain    ${up1}    ${vrf-net}    ${vrf}
    UP FIB Should Not Contain    ${up1}    ${vrf-net}
    UP FIB Should Not Contain    ${up1}    ${default-net}    ${vrf}
    FRR Reload Delta Should Be Empty    ${up1}

One Subscriber Comes Online In Each Instance
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    1
    Wait Until Keyword Succeeds    45s    1s
    ...    Sessions In VPP Should Be    ${up1}    1    192.168.123    customer-a

The VRF Session Is In The VRF's Table Only
    ${default} =    FIB Table    ${up1}
    ${vrf} =    FIB Table    ${up1}    customer-a
    Should Not Contain    ${default}    192.168.123.    the VRF subscriber leaked into the default table
    Should Not Contain    ${vrf}    10.1.1.    the default subscriber leaked into the VRF's table
    Should Not Contain    ${default}    10.100.1.    the VRF's uplink leaked into the default table
    Should Not Contain    ${vrf}    10.100.0.    the default uplink leaked into the VRF's table

Each Session's Traffic Crosses Its Own Uplink
    [Documentation]    Blaster verifies both flows of both sessions:
    ...    the VRF subscriber's through core1 and the core's VRF, the
    ...    default one's through core0 (each access interface is bound
    ...    to its own network interface behind the core).
    Wait For Traffic Flowing    ${subscribers}    ${session-count}
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}

*** Keywords ***
Deploy VRF Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy VRF Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    05-vrf-isolation    ${cover-nodes}
