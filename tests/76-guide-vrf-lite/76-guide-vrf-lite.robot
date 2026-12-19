# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The VRF-lite guide (docs/guides/vrf-lite.md), run as an operator would
follow it: the configuration is the one the page prints, committed with
the commands under it, and every case is a claim the page makes, read
through the CLI commands its "Check it works" names and, where the page
says "on the core", on the FRR core. bngblaster is one subscriber on
each circuit and the network behind the core in each instance.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../guides.robot

Suite Setup         Deploy Guide Lab
Suite Teardown      Destroy Guide Lab

*** Variables ***
${lab-name}         osvbng-guide-vrf-lite
${lab-file}         ${CURDIR}/76-guide-vrf-lite.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1

*** Test Cases ***
The User Plane Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The Guide's Configuration Commits Whole
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    vrf-lite    VRF-lite

The User Plane Applied The Configuration
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1

The Pools Show Their Instance And Group
    [Documentation]    The table under "Check it works": customer-a in
    ...    instance customer-a, homes in none, both of group access0,
    ...    nothing allocated and 90 free.
    ${pools} =    Run CLI    ${cp}    show    pools
    Should Match Regexp    ${pools}    (?m)^customer-a\\s+192\\.168\\.123\\.0/24\\s+customer-a\\s+access0\\s+0\\s+90$    ${pools}
    Should Match Regexp    ${pools}    (?m)^homes\\s+10\\.1\\.1\\.0/24\\s+-\\s+access0\\s+0\\s+90$    ${pools}

Each Instance Has Its Own BGP Session With The Core
    [Documentation]    "Each instance runs BGP in AS 65000 on up-1,
    ...    peering with the core's matching table over its own uplink."
    Wait For Core BGP Peer Established    ${core}    10.100.0.1
    Wait For Core BGP Peer Established    ${core}    10.100.1.1    customer-a

Each Pool Is On The Core In Its Own Table Only
    [Documentation]    "On the core, 10.1.1.0/24 is in the default table
    ...    only and 192.168.123.0/24 in the VRF only", each through its
    ...    own uplink.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    10.1.1.0/24    10.100.0.1
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    192.168.123.0/24    10.100.1.1    bgp    customer-a
    Core Route Should Be Absent    ${core}    192.168.123.0/24
    Core Route Should Be Absent    ${core}    10.1.1.0/24    customer-a

One Subscriber Comes Online On Each Circuit From Its Own Pool
    [Documentation]    "osvbng show subscribers lists one session on
    ...    circuit homes with an address from 10.1.1.0/24 and one on
    ...    customer-a with an address from 192.168.123.0/24, and each
    ...    pool shows one allocated."
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    2
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    2
    ${homes} =    Evaluate    [r for r in $rows if r['circuit'] == 'homes']
    ${customer} =    Evaluate    [r for r in $rows if r['circuit'] == 'customer-a']
    Length Should Be    ${homes}    1    ${rows}
    Length Should Be    ${customer}    1    ${rows}
    Should Start With    ${homes}[0][ipv4-address]    10.1.1.
    Should Start With    ${customer}[0][ipv4-address]    192.168.123.
    Pool Shown Should Hold    ${cp}    homes    1    89
    Pool Shown Should Hold    ${cp}    customer-a    1    89

Each Subscriber's Traffic Crosses Its Own Instance
    [Documentation]    Each subscriber reaches the network behind the
    ...    core in its own instance and is reached from it, which it can
    ...    only through its own uplink and the core's matching table.
    Wait For Traffic Flowing    ${subscribers}    2
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    2
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0

*** Keywords ***
Deploy Guide Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Guide Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    76-guide-vrf-lite    ${cover-nodes}
