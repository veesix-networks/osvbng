# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 27-api-pagination as the subscribers tree read whole (vbng #380;
research/gnmi-listener.md GL-20; ADR 0044 point 6, OS-40): gNMI has
no pagination, so v0's walk of 50 dual-stack IPoE sessions through
pages becomes one Get of the subscribers tree and one Subscribe ONCE
of it, each carrying every session the shard holds exactly once, and
the CLI's subscribers view with one row per session. The count is the
blaster's and VPP's; every entry holds its IPv4 address and its IPv6
leases.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Subscribers Lab
Suite Teardown      Destroy Subscribers Lab

*** Variables ***
${lab-name}         osvbng-gnmi-subscribers
${lab-file}         ${CURDIR}/28-gnmi-subscribers.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${sessions}         50

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

Fifty Dual-Stack Sessions Come Online
    [Documentation]    bngblaster's 50 sessions on the untagged circuit,
    ...    each with an IPv4 address, an IA_NA and an IA_PD, held by
    ...    the dataplane.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}    timeout=120s
    Wait For Sessions In VPP    ${up1}    ${sessions}
    Wait For IPv6 Sessions In VPP    ${up1}    ${sessions}
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}

One Get Lists Every Session Once
    [Documentation]    GL-20, OS-40: the tree carries exactly the
    ...    blaster's sessions, each id once, each entry established on
    ...    the member with its IPv4 address and both IPv6 leases.
    ${entries} =    Subscribers Over gNMI    ${cp}
    Length Should Be    ${entries}    ${sessions}
    ${ids} =    Evaluate    [e['id'] for e in $entries]
    ${distinct} =    Evaluate    len(set($ids))
    Should Be Equal As Integers    ${distinct}    ${sessions}    an id is listed twice: ${ids}
    FOR    ${e}    IN    @{entries}
        Should Be Equal As Strings    ${e}[state][status]    ESTABLISHED    ${e}[id] is ${e}[state][status]
        Should Be Equal As Strings    ${e}[state][forwarding-member]    up-lab-1
        Should Start With    ${e}[state][ipv4-address]    10.1.1.    ${e}[id] has ${e}[state][ipv4-address]
        ${v6} =    Subscriber Block    ${e}[state]    ipv6-lease
        Should Start With    ${v6}[ia-na][address]    2001:db8:2:    ${e}[id] IA_NA ${v6}
        Should Start With    ${v6}[ia-pd][address]    2001:db8:1    ${e}[id] IA_PD ${v6}
    END
    ${addresses} =    Evaluate    len(set(e['state']['ipv4-address'] for e in $entries))
    Should Be Equal As Integers    ${addresses}    ${sessions}    an IPv4 address is held twice

One Subscribe ONCE Lists Every Session Once
    [Documentation]    GL-20: the same tree over a Subscribe ONCE, one
    ...    id leaf per entry, the same ids as the Get.
    ${once} =    Subscribe Once Subscriber Ids    ${cp}
    Length Should Be    ${once}    ${sessions}    ${once}
    ${distinct} =    Evaluate    len(set($once))
    Should Be Equal As Integers    ${distinct}    ${sessions}    an id was sent twice: ${once}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${same} =    Evaluate    sorted($once) == sorted($ids)
    Should Be True    ${same}    the Subscribe's ids differ from the Get's

The CLI Lists Fifty Rows
    [Documentation]    OS-37 at scale: the subscribers view has one row
    ...    per entry with the same ids.
    ${rows} =    CLI Table    ${cp}    subscribers
    Length Should Be    ${rows}    ${sessions}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${cli-ids} =    Evaluate    sorted(r['id'] for r in $rows)
    ${sorted} =    Evaluate    sorted($ids)
    Should Be Equal    ${cli-ids}    ${sorted}

The Count Matches The Blaster's
    [Documentation]    The oracle's established count is the tree's.
    ${established} =    BNG Blaster Counter    ${subscribers}    sessions-established
    Should Be Equal As Integers    ${established}    ${sessions}
    ${sessions-in-tree} =    Subscribers Over gNMI    ${cp}
    Length Should Be    ${sessions-in-tree}    ${established}

*** Keywords ***
Deploy Subscribers Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Subscribers Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    28-gnmi-subscribers    ${cover-nodes}
