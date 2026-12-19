# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The resilient pair guide (docs/guides/resilient-pair.md), run as an
operator would follow it: the configuration is the one the page prints,
committed with the commands under it, every case is a claim the page
makes, read through the CLI commands it names, and the switchover is
the one its "Switch over" section types. The core router speaks OSPF
and iBGP as the page's diagram has it, with no authentication and no
timers of its own; bngblaster is one IPoE and one PPPoE subscriber on
the access network both user planes share.

What a failure does to the group (a port, a member, the core lost), and
restarts of each part, are tests/03-srg-switchover's,
tests/10-pppoe-switchover's and tests/20-restart-survival's.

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
${lab-name}         osvbng-guide-pair
${lab-file}         ${CURDIR}/78-guide-resilient-pair.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${active-member}    /access/resilience-groups/resilience-group[name=srg-1]/config/active-member

*** Test Cases ***
Both User Planes Attach To Their Dataplanes
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

The Guide's Configuration Commits Whole
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    resilient-pair    resilient pair

Both User Planes Applied The Configuration
    Wait Until Keyword Succeeds    120s    2s    The User Plane Applied It    ${cp}    up-1
    Wait Until Keyword Succeeds    120s    2s    The User Plane Applied It    ${cp}    up-2

The Group Is Placed With up-1 Active
    [Documentation]    "the members report operational-state ACTIVE and
    ...    BACKUP with condition UP, and osvbng show user-planes lists
    ...    both as associated."
    Wait Until Keyword Succeeds    60s    1s    Group Should Be Placed    up-1    up-2

The Pools Are Bound To The Group
    [Documentation]    The table under "The pools bound to the group":
    ...    homes of srg-1 with 241 addresses free.
    ${pools} =    Run CLI    ${cp}    show    pools
    Should Match Regexp    ${pools}    (?m)^homes\\s+10\\.1\\.1\\.0/24\\s+-\\s+srg-1\\s+0\\s+241$    ${pools}
    FOR    ${pool}    IN    homes6    homes-pd    homes-slaac
        Should Match Regexp    ${pools}    (?m)^${pool}\\s+\\S+\\s+-\\s+srg-1\\s+0\\s+\\d+$    ${pools}
    END

The Core Holds Both Paths And Uses The Active Member's
    [Documentation]    "the active member advertises it with
    ...    active-policy (pref-high, local preference 200) ... the
    ...    backup advertises it too, with backup-policy (pref-low,
    ...    local preference 50). The core holds both paths and uses the
    ...    active member's", in both families.
    Wait Until Keyword Succeeds    60s    1s    Core Should Prefer    10.254.0.1    10.254.0.2

Each Subscriber Is Listed Once, Forwarded By up-1
    [Documentation]    "With subscribers online, osvbng show
    ...    subscribers lists each session once, with resilience-group
    ...    srg-1 and forwarding-member up-1."
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    2
    Wait Until Keyword Succeeds    30s    1s    Every Session Is Forwarded By    up-1
    Wait For Traffic Flowing    ${subscribers}    2    flows=6

Each Member Shows Its Own View
    [Documentation]    "Each member's own view of the group and of its
    ...    BGP sessions": the backup's srg show reads the group not
    ...    active with its virtual MAC, and up-1's BGP summary its
    ...    session to the core router's loopback.
    ${out} =    Run CLI    ${cp}    show    osvbng-show:/srg[user-plane=up-2]
    ${groups} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal    ${groups}[0][name]    srg-1
    Should Be Equal    ${groups}[0][virtual_mac]    02:00:5e:00:01:01
    Should Not Be True    ${groups}[0][active]
    ${out} =    Run CLI    ${cp}    show    osvbng-show:/bgp-summary[user-plane=up-1]
    ${peer} =    Evaluate    json.loads($out)['ipv4Unicast']['peers']['10.254.0.100']    modules=json
    Should Be Equal    ${peer}[state]    Established

A Change Of active-member Switches Over With No Session Dropping
    [Documentation]    "Switch over", typed as the page types it: the
    ...    set, the diff's one line, the commit. Then "Every session's
    ...    forwarding-member becomes up-2", "the core's preference
    ...    moves with the pools' policies", and no session
    ...    renegotiates.
    ${flapped} =    Sessions Flapped    ${subscribers}
    Run CLI    ${cp}    configure
    Run CLI    ${cp}    set    ${active-member}    up-2
    ${diff} =    Run CLI    ${cp}    diff
    Should Contain    ${diff}    update ${active-member} = up-2 (was up-1)
    ${out} =    Run CLI    ${cp}    commit    -m    switch srg-1 to up-2
    Should Match Regexp    ${out}    ^committed generation \\d+$
    Wait Until Keyword Succeeds    30s    1s    Group Should Be Placed    up-2    up-1
    Wait Until Keyword Succeeds    30s    1s    Every Session Is Forwarded By    up-2
    Wait Until Keyword Succeeds    30s    1s    Core Should Prefer    10.254.0.2    10.254.0.1
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    Sessions Established Should Be    ${subscribers}    2
    Traffic Still Flows

Setting active-member Back Returns The Group
    [Documentation]    "set active-member back to up-1 to return."
    ${flapped} =    Sessions Flapped    ${subscribers}
    Run CLI    ${cp}    configure
    Run CLI    ${cp}    set    ${active-member}    up-1
    Run CLI    ${cp}    commit    -m    return srg-1 to up-1
    Wait Until Keyword Succeeds    30s    1s    Group Should Be Placed    up-1    up-2
    Wait Until Keyword Succeeds    30s    1s    Every Session Is Forwarded By    up-1
    Wait Until Keyword Succeeds    30s    1s    Core Should Prefer    10.254.0.1    10.254.0.2
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    Traffic Still Flows
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    20s    1s    Subscribers Shown Should Be    ${cp}    0

*** Keywords ***
Deploy Guide Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Guide Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    78-guide-resilient-pair    ${cover-nodes}

Group Should Be Placed
    [Documentation]    `osvbng show srg`: the first member requested
    ...    and reporting ACTIVE, the second BACKUP, both with condition
    ...    UP, and both user planes associated.
    [Arguments]    ${active}    ${backup}
    ${rows} =    CLI Table    ${cp}    srg
    FOR    ${member}    ${state}    IN    ${active}    ACTIVE    ${backup}    BACKUP
        ${mine} =    Evaluate    [r for r in $rows if r['resilience-group'] == 'srg-1' and r['user-plane'] == $member]
        Length Should Be    ${mine}    1    ${rows}
        Should Be Equal    ${mine}[0][requested-state]    ${state}    ${mine}
        Should Be Equal    ${mine}[0][operational-state]    ${state}    ${mine}
        Should Be Equal    ${mine}[0][condition]    UP    ${mine}
    END
    ${planes} =    CLI Table    ${cp}    user-planes
    FOR    ${plane}    IN    @{planes}
        Should Be Equal    ${plane}[associated]    true    ${plane}
    END

Core Should Prefer
    [Documentation]    The core holds the IPv4 pool from both members,
    ...    the first with local preference 200 and the second with 50.
    [Arguments]    ${active}    ${backup}
    Core Path From Should Have Local Preference    ${core}    10.1.1.0/24    ${active}    200
    Core Path From Should Have Local Preference    ${core}    10.1.1.0/24    ${backup}    50

Every Session Is Forwarded By
    [Arguments]    ${member}
    ${rows} =    Subscribers Shown Should Be    ${cp}    2
    FOR    ${row}    IN    @{rows}
        Should Be Equal    ${row}[status]    ESTABLISHED    ${row}
        Should Be Equal    ${row}[resilience-group]    srg-1    ${row}
        Should Be Equal    ${row}[forwarding-member]    ${member}    ${row}
    END

Traffic Still Flows
    [Documentation]    Every flow of both subscribers is still received
    ...    at a rate, read after the change it follows.
    Wait Until Keyword Succeeds    30s    2s    Flows Should Be Receiving

Flows Should Be Receiving
    FOR    ${session}    IN    1    2
        ${flows} =    Session Stream Flow Ids    ${subscribers}    ${session}
        Should Not Be Empty    ${flows}    session ${session} has no flows
        FOR    ${flow}    IN    @{flows.values()}
            ${info} =    Stream Flow Rate    ${subscribers}    ${flow}
            Should Be True    ${info}[rx-pps] > 0    flow ${flow} of session ${session} receives nothing: ${info}
        END
    END
