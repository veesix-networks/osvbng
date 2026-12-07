# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 20-routing-policy on the osvbng-routing-policy module (ADR 0038
points 3, 5 and 12; design/routing.md "The YANG"): one UP in AS 64500
peering eBGP over its uplink with an FRR core in AS 64501. The core
announces two allowed prefixes, two bogons, a prefix tagged with the
blackhole community and a prefix carrying a private AS; the UP's import
policy denies by prefix set, community set and as-path set and tags what
it accepts with a local preference, a community and a large community.
The pool rides the one-member group with a policy that tags it with an
internal community; the export policy prepends the AS twice and strips
the internal community on the way to the core, and lets the rest
through. Connected routes are redistributed through a policy that
permits the UP's loopback alone. Every object is asserted by its effect
on a real session, on the UP's table or the core's, never by the text
of the rendered file alone.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot

Suite Setup         Deploy Policy Lab
Suite Teardown      Destroy Policy Lab

*** Variables ***
${lab-name}         osvbng-routing-policy
${lab-file}         ${CURDIR}/13-routing-policy.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${session-count}    1
${pool}             10.1.1.0/24
${up-link}          10.0.0.1
${blaster-net}      10.100.0.0/24

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

The UP Converges
    Wait For Audit Clean    ${cp}    up-lab-1

The eBGP Session Establishes
    [Documentation]    FRR requires a policy in each direction of an
    ...    eBGP session before it exchanges routes; the import and
    ...    export policies of the neighbor's family are those.
    Wait For Core BGP Peer Established    ${core}    ${up-link}

# --- Import policy ---

Allowed Prefixes Are Accepted And Tagged
    [Documentation]    The permit statement at the end of PEER-IN sets
    ...    local preference 150 and adds the standard community
    ...    64500:100 and the large community 64500:100:200 to what the
    ...    denies let through.
    FOR    ${prefix}    IN    192.0.2.0/24    198.51.100.0/24
        ${path} =    Wait Until Keyword Succeeds    30s    1s
        ...    UP BGP Should Hold    ${up1}    ${prefix}
        Should Be Equal As Integers    ${path}[locPrf]    150    ${prefix} carries local preference ${path}[locPrf]
        Should Contain    ${path}[community]    64500:100    ${prefix} is not tagged with the community: ${path}
        Should Contain    ${path}[largeCommunity]    64500:100:200    ${prefix} is not tagged with the large community: ${path}
    END

Bogons Are Denied By Prefix Set
    [Documentation]    PEER-IN's first statement denies BOGONS-V4;
    ...    neither rfc1918 prefix reaches the UP's table.
    UP BGP Should Not Hold    ${up1}    10.0.0.0/8
    UP BGP Should Not Hold    ${up1}    172.16.0.0/12

The Blackhole Community Is Denied By Community Set
    [Documentation]    The core tags 203.0.113.1/32 with 64500:666 on
    ...    the way out; PEER-IN's second statement denies the BLACKHOLE
    ...    set.
    UP BGP Should Not Hold    ${up1}    203.0.113.1/32

A Private AS In The Path Is Denied By As-Path Set
    [Documentation]    The core prepends 64512 to 198.18.0.0/15;
    ...    PEER-IN's third statement denies the PRIVATE-ASN regex.
    UP BGP Should Not Hold    ${up1}    198.18.0.0/15

# --- Export policy ---

The Pool Leaves Prepended And Without The Internal Community
    [Documentation]    The pool's own policy tags it with 64500:999 at
    ...    origination (visible in the UP's table); PEER-OUT matches
    ...    OWN-PREFIXES-V4, prepends 64500 twice and deletes the
    ...    INTERNAL-COMMS set, so the core sees the AS path 64500 64500
    ...    64500 and no 64500:999.
    ${own} =    Wait Until Keyword Succeeds    30s    1s
    ...    UP BGP Should Hold    ${up1}    ${pool}
    Should Contain    ${own}[community]    64500:999    the pool is not tagged at origination: ${own}
    ${path} =    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From    ${core}    ${pool}    ${up-link}
    Should Be Equal    ${path}[aspath]    64500 64500 64500    the core sees the pool with AS path "${path}[aspath]"
    Should Not Contain    ${path}[community]    64500:999    the internal community reached the core: ${path}

# --- Redistribution policy ---

Only The Permitted Connected Route Is Redistributed
    [Documentation]    REDIST-FILTER permits the UP's loopback alone:
    ...    the core learns 10.254.0.1/32 from the UP and not the link
    ...    prefix, which is connected on the UP too (the core holds the
    ...    link as its own connected route, so the check is on the
    ...    paths from the UP).
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From    ${core}    10.254.0.1/32    ${up-link}
    Core Should Hold No Path From    ${core}    10.0.0.0/30    ${up-link}
    Core Should Hold No Path From    ${core}    10.1.1.1/32    ${up-link}

# --- Rendering ---

The Policy Objects Are Rendered Ahead Of BGP And The File Is What Runs
    [Documentation]    FRR's running configuration carries the sets and
    ...    route maps under their configured names, before the router
    ...    bgp block that names them, and frr-reload finds nothing to
    ...    change (ADR 0038 point 6).
    ${running} =    Vtysh On UP    ${up1}    show running-config
    FOR    ${line}    IN    ip prefix-list BOGONS-V4    ip prefix-list OWN-PREFIXES-V4    ip prefix-list REDIST-ALLOWED-V4
    ...    bgp community-list standard BLACKHOLE    bgp community-list standard INTERNAL-COMMS    bgp as-path access-list PRIVATE-ASN
    ...    route-map PEER-IN    route-map PEER-OUT    route-map REDIST-FILTER    route-map TAG-INTERNAL
        Should Contain    ${running}    ${line}    "${line}" is not in up1's running configuration
    END
    ${policy} =    Evaluate    $running.index("ip prefix-list")
    ${bgp} =    Evaluate    $running.index("router bgp")
    Should Be True    ${policy} < ${bgp}    the policy objects are rendered after router bgp
    FRR Reload Delta Should Be Empty    ${up1}

# --- Forwarding on the exchanged routes ---

A Subscriber's Traffic Rides The Exchanged Routes
    [Documentation]    The core's connected network behind it reaches the
    ...    UP by eBGP into VPP's table and the pool reaches the core, so
    ...    one subscriber's traffic is verified both ways.
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up1}    ${blaster-net}    bgp
    UP FIB Should Contain    ${up1}    ${blaster-net}
    Core Route Should Be Via    ${core}    ${pool}    ${up-link}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}

*** Keywords ***
Deploy Policy Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Policy Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    13-routing-policy    ${cover-nodes}
