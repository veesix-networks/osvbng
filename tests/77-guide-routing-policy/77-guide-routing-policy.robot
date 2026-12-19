# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The routing policy guide (docs/guides/routing-policy.md), run as an
operator would follow it: the configuration is the one the page prints,
committed with the commands under it, and every case is a claim the
page makes, read through the CLI commands its "Check it works" names
and, where the page says "on the transit router", there. The transit
router is tests/13-routing-policy's: it announces two prefixes the
import policy accepts, two bogons, a route tagged 64500:666 and a route
through AS 64512.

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
${lab-name}         osvbng-guide-routing-policy
${lab-file}         ${CURDIR}/77-guide-routing-policy.clab.yml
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
    Commit The Guide    ${cp}    routing-policy    routing policy

The User Plane Applied The Configuration
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1

The BGP Session Is Shown Established With Both Policies On It
    [Documentation]    "The BGP session and what it exchanged, from the
    ...    user plane's FRR": the summary shows the transit peer in AS
    ...    64501 established from AS 64500, and the neighbour its
    ...    import and export policies.
    ${peer} =    Wait Until Keyword Succeeds    45s    1s    Shown Transit Peer
    Should Be Equal As Integers    ${peer}[remoteAs]    64501
    Should Be Equal As Integers    ${peer}[localAs]    64500
    ${out} =    Run CLI    ${cp}    show    osvbng-show:/bgp-neighbors[user-plane=up-1]
    ${family} =    Evaluate    json.loads($out)['10.0.0.2']['addressFamilyInfo']['ipv4Unicast']    modules=json
    Should Be Equal    ${family}[routeMapForIncomingAdvertisements]    PEER-IN
    Should Be Equal    ${family}[routeMapForOutgoingAdvertisements]    PEER-OUT

The Applied Policy Objects Are Shown
    [Documentation]    "The applied policy objects": `osvbng show
    ...    /routing-policy` lists every set and policy the
    ...    configuration defines.
    ${shown} =    Run CLI    ${cp}    show    /routing-policy
    ${document} =    Guide Configuration    routing-policy
    ${names} =    Evaluate    sorted(set(re.findall(r'"name": "([A-Z][A-Z0-9-]+)"', $document)))    modules=re
    Should Not Be Empty    ${names}
    FOR    ${name}    IN    @{names}
        Should Contain    ${shown}    [name=${name}]    ${name} is not shown
    END

The Pool Reaches The Transit Router Prepended And Without The Internal Community
    [Documentation]    "On the transit router, the pool 10.1.1.0/24
    ...    arrives with AS path 64500 64500 64500 and without
    ...    64500:999."
    ${path} =    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From    ${core}    10.1.1.0/24    10.0.0.1
    Should Be Equal    ${path}[aspath]    64500 64500 64500
    Should Not Contain    ${path}[community]    64500:999

The Loopback Is The Only Connected Route The Transit Router Learns
    [Documentation]    "10.254.0.1/32 is the only connected route
    ...    learnt from the user plane": not the link, not the gateway.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From    ${core}    10.254.0.1/32    10.0.0.1
    Core Should Hold No Path From    ${core}    10.0.0.0/30    10.0.0.1
    Core Should Hold No Path From    ${core}    10.1.1.1/32    10.0.0.1

Accepted Routes Carry The Local Preference And Both Communities
    [Documentation]    "On the user plane, accepted routes carry local
    ...    preference 150 and both communities."
    FOR    ${prefix}    IN    192.0.2.0/24    198.51.100.0/24
        ${path} =    Wait Until Keyword Succeeds    30s    1s
        ...    UP BGP Should Hold    ${up1}    ${prefix}
        Should Be Equal As Integers    ${path}[locPrf]    150
        Should Contain    ${path}[community]    64500:100
        Should Contain    ${path}[largeCommunity]    64500:100:200
    END

What The Import Policy Denies Is Absent
    [Documentation]    "10.0.0.0/8, 172.16.0.0/12, a route tagged
    ...    64500:666 and a route through AS 64512 are absent."
    FOR    ${prefix}    IN    10.0.0.0/8    172.16.0.0/12    203.0.113.1/32    198.18.0.0/15
        UP BGP Should Not Hold    ${up1}    ${prefix}
    END

A Subscriber's Traffic Rides The Exchanged Routes
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    Wait For Traffic Flowing    ${subscribers}    1
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    1
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0

*** Keywords ***
Deploy Guide Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Guide Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    77-guide-routing-policy    ${cover-nodes}

Shown Transit Peer
    [Documentation]    The transit peer of `osvbng show
    ...    'osvbng-show:/bgp-summary[user-plane=up-1]'`, once
    ...    established.
    ${out} =    Run CLI    ${cp}    show    osvbng-show:/bgp-summary[user-plane=up-1]
    ${peer} =    Evaluate    json.loads($out)['ipv4Unicast']['peers']['10.0.0.2']    modules=json
    Should Be Equal    ${peer}[state]    Established    ${peer}
    RETURN    ${peer}
