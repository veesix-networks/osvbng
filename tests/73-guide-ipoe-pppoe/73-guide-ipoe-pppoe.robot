# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The IPoE and PPPoE guide (docs/guides/ipoe-pppoe.md), run as an
operator would follow it: the configuration is the one the page prints,
committed with the commands under it, and every case is a claim the
page makes, read through the CLI commands its "Check it works" names.
bngblaster is one IPoE client on VLAN 200 and one PPPoE client on S-VLAN
100 and C-VLAN 7, and the core router at 10.100.0.2.

The page has the configuration committed before the user plane first
starts, so that the dataplane launches with its two workers. A lab's
user plane is running before anything is committed, so the suite takes
the other road the page points to (User planes, "Restarting the
dataplane"): the settings are held as pending and `osvbng request
user-planes user-plane up-1 restart-dataplane` starts the dataplane
with them.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot
Resource            ../guides.robot

Suite Setup         Deploy Guide Lab
Suite Teardown      Destroy Guide Lab

*** Variables ***
${lab-name}         osvbng-guide-ipoe-pppoe
${lab-file}         ${CURDIR}/73-guide-ipoe-pppoe.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1

@{seeds}            1    2    3

*** Test Cases ***
The User Plane Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The Guide's Configuration Commits Whole
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    ipoe-pppoe    IPoE and PPPoE

The Dataplane Runs Its Two Workers With No Restart Pending
    [Documentation]    "Two workers and 65536 packet buffers per NUMA
    ...    node. These are read when the dataplane starts", and "up-1
    ...    is associated with pending-dataplane-restart false". A
    ...    dataplane that started before the commit holds them as
    ...    pending until the action restarts it.
    ${row} =    Wait Until Keyword Succeeds    30s    1s    User Plane Row
    IF    $row['pending-dataplane-restart'] == 'true'
        ${out} =    Run CLI    ${cp}    request    user-planes    user-plane    up-1    restart-dataplane    acknowledge-disruption    true    -m    the guide's launch settings
        Should Match Regexp    ${out}    (?m)^pending-dataplane-restart: false$
    END
    ${row} =    User Plane Row
    Should Be Equal    ${row}[associated]    true
    Should Be Equal    ${row}[pending-dataplane-restart]    false
    ${threads} =    Execute VPP Command    ${up1}    show threads
    Should Contain    ${threads}    vpp_wk_1    fewer than two workers: ${threads}
    Should Not Contain    ${threads}    vpp_wk_2    more than two workers: ${threads}
    # What the dataplane was started with: its pool is that many
    # buffers rounded up to whole hugepages, which on a host with 1 GiB
    # pages is several times the number.
    ${rc}    ${conf} =    Docker Exec    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    buffers-per-numa 65536    ${conf}

The User Plane Applied The Configuration
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1

The Default Routes Point At The Core Router
    [Documentation]    "static under the default instance sends
    ...    0.0.0.0/0 and ::/0 from up-1 to the core router."
    Wait Until Keyword Succeeds    30s    1s    Default Routes Should Point At The Core

One Subscriber Of Each Protocol Comes Online On Its Own Circuit
    [Documentation]    "There is one IPOE session on circuit ipoe and
    ...    one PPPOE session on circuit pppoe, both ESTABLISHED; homes
    ...    shows two addresses allocated." The IPoE client is admitted
    ...    by its MAC address, which is its username; the PPPoE client
    ...    is user1.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    2
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    2
    ${ipoe} =    Evaluate    [r for r in $rows if r['access-protocol'] == 'IPOE']
    ${pppoe} =    Evaluate    [r for r in $rows if r['access-protocol'] == 'PPPOE']
    Length Should Be    ${ipoe}    1    ${rows}
    Length Should Be    ${pppoe}    1    ${rows}
    Should Be Equal    ${ipoe}[0][circuit]    ipoe
    Should Be Equal    ${ipoe}[0][status]    ESTABLISHED
    Should Be Equal    ${ipoe}[0][username]    ${ipoe}[0][mac-address]
    Should Be Equal    ${pppoe}[0][circuit]    pppoe
    Should Be Equal    ${pppoe}[0][status]    ESTABLISHED
    Should Be Equal    ${pppoe}[0][username]    user1
    Pool Shown Should Hold    ${cp}    homes    2    88

Each Protocol Draws From Its Own IPv6 Pools
    [Documentation]    "Separate IPv6 pools. The IPoE profile's IA_NA
    ...    pool and delegation pool, the PPPoE profile's /64 SLAAC pool
    ...    and its delegation pool."
    Wait Until Keyword Succeeds    20s    1s    Each IPv6 Pool Should Hold    1

The Sessions Are Counted By Protocol, Group And User Plane
    [Documentation]    "osvbng show
    ...    /subscriber-management/statistics/sessions counts the
    ...    sessions by protocol, group and user plane."
    ${counts} =    Run CLI    ${cp}    show    /subscriber-management/statistics/sessions
    FOR    ${protocol}    IN    IPOE    PPPOE
        Should Match Regexp    ${counts}    (?m)^session-count\\[status=ESTABLISHED\\]\\[access-protocol=${protocol}\\]\\[resilience-group=access0\\]\\[user-plane=up-1\\]\\n(?: {2,}.*\\n)*? {4}count: 1$    ${counts}
    END

Both Subscribers' Traffic Forwards Both Ways In Both Families
    Wait For Traffic Flowing    ${subscribers}    2    flows=6

The Clients Leave And The Pools Are Whole
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0
    Pool Shown Should Hold    ${cp}    homes    0    90
    Each IPv6 Pool Should Hold    0

An Engineer Typing It A Step At A Time Ends Where The Guide Does
    [Tags]    engineer
    An Engineer Ends Where The Guide Does    ${cp}    ipoe-pppoe    ${CURDIR}/walk.txt

An Engineer Who Mistypes, Asks, Discards And Commits Out Of Turn Ends There Too
    [Documentation]    Three engineers, a seed each: the suite's seeds.
    [Tags]    engineer    slow
    FOR    ${seed}    IN    @{seeds}
        An Engineer Ends Where The Guide Does    ${cp}    ipoe-pppoe    ${CURDIR}/walk.txt    ${seed}
    END

The Box The Engineer Built Serves Both Subscribers
    [Tags]    engineer
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1
    ${row} =    User Plane Row
    Should Be Equal    ${row}[pending-dataplane-restart]    false
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    2
    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    2
    Wait For Traffic Flowing    ${subscribers}    2    flows=6
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0
*** Keywords ***
Deploy Guide Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Guide Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    73-guide-ipoe-pppoe    ${cover-nodes}

User Plane Row
    ${rows} =    CLI Table    ${cp}    user-planes
    ${mine} =    Evaluate    [r for r in $rows if r['name'] == 'up-1']
    Length Should Be    ${mine}    1    up-1 is not in: ${rows}
    Should Be Equal    ${mine}[0][associated]    true    ${mine}
    RETURN    ${mine}[0]

Default Routes Should Point At The Core
    ${v4} =    Execute VPP Command    ${up1}    show ip fib 0.0.0.0/0
    Should Contain    ${v4}    10.100.0.2    ${v4}
    ${v6} =    Execute VPP Command    ${up1}    show ip6 fib ::/0
    Should Contain    ${v6}    2001:db8:ffff::2    ${v6}

Each IPv6 Pool Should Hold
    [Arguments]    ${allocated}
    FOR    ${pool}    IN    homes-na    homes-pd    ppp-slaac    ppp-pd
        Pool Shown Should Hold    ${cp}    ${pool}    ${allocated}
    END
