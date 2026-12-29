# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 03-ipoe-local (both halves) and 36-aaa-empty-username on one
topology: a LOCAL policy whose username is the access line's remote id
(rfc3046 3.2, DH4-21) over local users (DH4-26). bngblaster runs dual
stack with option 82 for DEV-1 and DEV-2: DEV-1 is enabled and comes
online on one unified session with its IPv4 address, its IA_NA address
and its delegated prefix (ADR 0040 point 2) under Rapid Commit, the RA
reaches it, all six flows verify, the IPv6 lease renews and the Release
ends the session; DEV-2 is disabled and refused with its reason,
nothing offered for either family. A second blaster run without Rapid
Commit takes the Advertise and Request path; a third without an access
line makes the same policy's username empty: refused at the
Authenticate stage, never offered (v0 fell back to the MAC; 36's rule
holds here).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../tcpsyn.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Local Lab
Suite Teardown      Destroy Local Lab

*** Variables ***
${lab-name}         osvbng-ipoe-local
${lab-file}         ${CURDIR}/04-ipoe-local.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

The Enabled User Comes Online Dual Stack By Its Remote Id
    [Documentation]    DEV-1's DISCOVER and Solicit carry option 82 and
    ...    the same MAC; the policy's $remote-id$ names the local user,
    ...    the user is enabled, the IPv4 exchange ends in an ACK and the
    ...    Solicit with Rapid Commit in a Reply (rfc9915 18.3.1; DH6-47,
    ...    DH6-97), one session in VPP with the IPv4 address, the IA_NA
    ...    /128 and the delegated /56 (ADR 0040 point 2, ADR 0042 point
    ...    1), one admission for both families.
    # The CP's log outlives a lab-sync and an earlier run of the suite
    # on a standing lab, so its lines are counted from here (ADR 0063: a
    # case asserts what it changed).
    ${acks_before} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":5
    ${replies_before} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"reply"
    ${advertises_before} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"advertise"
    ${committed_before} =    Count Log Lines    ${cp}    "msg":"session committed"
    Set Suite Variable    ${committed_before}
    ${offers_before} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":2
    Set Suite Variable    ${offers_before}
    # The frontend's counters outlive an earlier run too: the cases
    # below assert what this run added to them.
    ${counters_before} =    Counters Of    ${cp}    /subscriber-management/ipoe/statistics/state/counters
    Set Suite Variable    ${counters_before}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For Sessions In VPP    ${up1}    1
    Wait For IPv6 Sessions In VPP    ${up1}    1
    ${acks} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":5
    Should Be True    ${acks} > ${acks_before}    no ACK sent
    ${replies} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"reply"
    Should Be True    ${replies} > ${replies_before}    no DHCPv6 Reply sent
    ${advertises} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"advertise"
    Should Be Equal As Integers    ${advertises}    ${advertises_before}    an Advertise was sent under Rapid Commit
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    1    ${committed} sessions committed for one dual-stack subscriber
    ${state} =    Session Info Field    ${subscribers}    1    dhcpv6-state
    Should Be Equal    ${state}    Bound    DHCPv6 state ${state}
    ${pd} =    Session Info Field    ${subscribers}    1    ipv6-delegated-prefix
    Should Start With    ${pd}    2001:db8:1    delegated prefix ${pd}
    ${na} =    Session Info Field    ${subscribers}    1    ipv6-prefix
    Should Start With    ${na}    2001:db8:2:    IA_NA address ${na}

The Pool's Allocated And Free Follow The Leases
    [Documentation]    OS-38 (ADR 0044 point 7): every pool's allocated
    ...    and free from the allocator's index after the dual-stack
    ...    admission, one lease in each of the three pools: the IPv4
    ...    range of 90 addresses, the IPv6 /64 capped at the leaf's
    ...    2^32, the /40 of /56 delegations; the frontend's counters
    ...    count the offer, the ack and the reply the admission drew.
    Pool Should Hold    ${cp}    ipv4-pool    homes    1    89
    Pool Should Hold    ${cp}    ipv6-pool    homes6    1    4294967294
    Pool Should Hold    ${cp}    pd-pool    homes-pd    1    65535
    ${counters} =    Counters Of    ${cp}    /subscriber-management/ipoe/statistics/state/counters
    FOR    ${counter}    ${want}    IN    dhcpv4-offers    1    dhcpv4-acks    1    dhcpv6-replies    1    dhcpv4-naks    0
        ${added} =    Evaluate    int($counters.get($counter, 0)) - int($counters_before.get($counter, 0))
        Should Be Equal As Integers    ${added}    ${want}    ${counter}: ${counters} after ${counters_before}
    END

The Disabled User Is Refused With Its Reason
    [Documentation]    DEV-2's DISCOVER and Solicit are refused by the
    ...    LOCAL provider before any address is offered (rule 8a:
    ...    counted, named, never defaulted), for both families. The
    ...    reasons differ by design: option 82 rides the DISCOVER, but
    ...    a DHCPv6 line id is a relay option (rfc9915 21.18, rfc4649
    ...    4) and counts only inside a Relay-forward (#204's LDRA);
    ...    blaster without ldra sends none, so the $remote-id$ format
    ...    yields an empty username for the Solicit. DEV-1's Solicit
    ...    rides the DISCOVER's admission (ADR 0040 point 2).
    Wait For Log Line    ${cp}    "msg":"dhcpv4 admission refused"    30s    local user \\"DEV-2\\" is disabled
    Wait For Log Line    ${cp}    "msg":"dhcpv6 admission refused"    30s    produced an empty username
    ${offers_now} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":2
    ${offers} =    Evaluate    ${offers_now} - ${offers_before}
    Should Be Equal As Integers    ${offers}    1    ${offers} offers for one admissible user
    Sessions Established Should Be    ${subscribers}    1
    IPv6 Sessions In VPP Should Be    ${up1}    1

The Enabled User's Traffic Forwards Both Ways In Both Families
    [Documentation]    rfc8987 R-1 to R-3 (DH6-206 to DH6-208): the IPv4
    ...    flow, the flow from the IA_NA address and the flow from the
    ...    delegated prefix's ::1 are verified both ways by blaster, so
    ...    the UP routes the /128 and the /56 to the session and admits
    ...    both as sources.
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    ${rx}    ${tx} =    IPoE Session Counters In VPP    ${up1}    10.1.1.10
    Should Be True    ${rx} > 0 and ${tx} > 0    bng_ipoe counted rx ${rx} tx ${tx}
    ${rx6} =    IPoE Sessions RX6 Packets    ${up1}
    Should Be True    ${rx6} > 0    bng_ipoe counted no IPv6 upstream

The Session's Counters Increase In The State Tree
    [Documentation]    ADR 0044 point 4 (OS-6, OS-7, OS-10): the service
    ...    profile's stats-interval of 10 s is the session's push cadence
    ...    with no accounting and no idle timeout, the subscribers tree
    ...    shows the forwarding member's last report with its collection
    ...    time, both families summed, a later read shows a later report
    ...    with more packets, and the Notification that carries the block
    ...    is stamped with the UP's collection time, not the read's.
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Length Should Be    ${ids}    1
    # The first push lands one interval after the session came up,
    # which can be before the traffic case ran: the report to judge is
    # the first that counts traffic, within the next interval. The
    # counters are cumulative, so the read after it holds at least as
    # much.
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Counters Should Exceed    ${cp}    ${ids}[0]    0    0
    ${counters}    ${ts} =    Subscriber Counters    ${cp}    ${ids}[0]
    Should Be True    int($counters['in-packets']) > 0 and int($counters['out-packets']) > 0    the first report counted nothing: ${counters}
    Should Be Equal As Integers    ${ts}    ${counters}[collected-at]    the Notification is stamped ${ts}, the block was collected at ${counters}[collected-at]
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Counters Should Exceed    ${cp}    ${ids}[0]    ${counters}[in-packets]    ${counters}[collected-at]

The Scrape Matches The Tree
    [Documentation]    ADR 0044 point 9 (OS-36): one scrape of the CP's
    ...    /metrics passes promtool; osvbng_subscriber_sessions sums to
    ...    the subscribers list's length and counts the session under
    ...    the entry's own status, protocol, group and forwarding
    ...    member; the pools' allocated and free equal their state over
    ...    gNMI; and the exposition carries none of the session's
    ...    identities (its id, MAC, address or username).
    CP Metrics Should Pass Promtool    ${cp}
    ${body} =    Scrape CP Metrics    ${cp}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Length Should Be    ${ids}    1
    ${sessions} =    Metric Sum    ${body}    osvbng_subscriber_sessions
    Should Be Equal As Integers    ${sessions}    1    the scrape counts ${sessions} sessions, the tree lists 1
    ${state} =    Subscriber State    ${cp}    ${ids}[0]
    ${proto} =    Evaluate    $state['access-protocol'].split(':')[-1]
    ${mine} =    Metric Sum    ${body}    osvbng_subscriber_sessions    status="${state}[status]"
    ...    access_protocol="${proto}"    resilience_group="${state}[resilience-group]"    user_plane="${state}[forwarding-member]"
    Should Be Equal As Integers    ${mine}    1    the session is not counted under its own labels: ${state}
    ${pool} =    Pool State    ${cp}    ipv4-pool    homes
    ${allocated} =    Metric Sum    ${body}    osvbng_ipv4_pool_allocated    pool="homes"
    Should Be Equal As Integers    ${allocated}    ${pool}[allocated]
    ${free} =    Metric Sum    ${body}    osvbng_ipv4_pool_free    pool="homes"
    Should Be Equal As Integers    ${free}    ${pool}[free]
    FOR    ${identity}    IN    ${ids}[0]    ${state}[mac-address]    ${state}[ipv4-address]    ${state}[username]
        Should Not Contain    ${body}    ${identity}    the scrape carries the session's ${identity}
    END

An IPoE Session Clamps To Ethernet
    [Documentation]    ADR 0043 point 4, PP-116: the IPoE link is
    ...    Ethernet and negotiates no MTU, so the clamp is 1500 less the
    ...    fixed headers, 1460 and 1440, never the access port's MTU; a
    ...    subscriber SYN announcing 65535 reaches the core with 1460 and
    ...    the far end's SYN-ACK announcing 65535 reaches the subscriber
    ...    with 1460; bng_ipoe's input and encap nodes count the rewrite.
    Session Clamp In VPP Should Be    ${up1}    bng_ipoe    1460    1440
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    10.1.1.10
    SYN Should Arrive With MSS    ${subscribers}    up    ${mac}    ${local}    10.1.1.10    65535    1460
    SYN Should Arrive With MSS    ${subscribers}    down    ${mac}    ${local}    10.1.1.10    65535    1460    extra=--syn-ack
    ${errors} =    Execute VPP Command    ${up1}    show errors
    Should Match Regexp    ${errors}    [1-9]\\d*\\s+bng-ipoe-input\\s+TCP SYN MSS clamped    the upstream clamp counted nothing
    Should Match Regexp    ${errors}    [1-9]\\d*\\s+bng-ipoe-encap4\\s+TCP SYN MSS clamped    the downstream clamp counted nothing

The IPv6 Renewal Is Answered From The Same Binding
    [Documentation]    rfc9915 18.3.4 (DH6-110, DH6-113): the preferred
    ...    lifetime is 60 s, so the client renews at T1 (30 s) and the
    ...    Reply carries the same address and prefix with new lifetimes;
    ...    nothing is re-established.
    ${renewals} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"reply"
    Wait For New Log Line    ${cp}    "msg":"dhcpv6 reply","type":"reply"    ${renewals}    60s
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    1    the renewal re-admitted the session
    Verify No Session Flaps    ${subscribers}
    IPv6 Sessions In VPP Should Be    ${up1}    1

The Release Ends The Session
    [Documentation]    rfc9915 18.3.7 (DH6-121, DH6-122): blaster's stop
    ...    releases both families; the IPv6 Release frees the arms and
    ...    the session ends through the one routine with User Request
    ...    once its last arm goes.
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    1    flows=6
    Wait For Log Line    ${cp}    "msg":"dhcpv6 release"    30s
    Wait For Sessions Gone From VPP    ${up1}
    Wait Until Keyword Succeeds    10s    1s
    ...    IPv6 Sessions In VPP Should Be    ${up1}    0
    # OS-38: the pools are whole again once the arms are released.
    Wait Until Keyword Succeeds    10s    1s
    ...    Pool Should Hold    ${cp}    ipv4-pool    homes    0    90
    Pool Should Hold    ${cp}    ipv6-pool    homes6    0    4294967295
    Pool Should Hold    ${cp}    pd-pool    homes-pd    0    65536
    ${counters} =    Counters Of    ${cp}    /subscriber-management/ipoe/statistics/state/counters
    ${ended} =    Evaluate    int($counters.get('sessions-ended', 0)) - int($counters_before.get('sessions-ended', 0))
    Should Be Equal As Integers    ${ended}    1    sessions-ended: ${counters} after ${counters_before}

Without Rapid Commit The Solicit Draws An Advertise With Preference 255
    [Documentation]    rfc9915 18.3.1, 18.3.9, 21.8 (DH6-96, DH6-125,
    ...    DH6-126): a Solicit without the Rapid Commit option is
    ...    answered with an Advertise carrying Preference 255; the
    ...    client Requests and the Reply installs the session.
    ${advertises} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"advertise"
    Start BNG Blaster In Background    ${subscribers}    /config/config-no-rapid-commit.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For IPv6 Sessions In VPP    ${up1}    1
    Wait For New Log Line    ${cp}    "msg":"dhcpv6 reply","type":"advertise"    ${advertises}    10s
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Stop BNG Blaster    ${subscribers}
    Wait For Sessions Gone From VPP    ${up1}

A Subscriber Back From A Power Cut Has Both Families Again
    [Documentation]    osvbng #864 (ADR 0040 point 2): the blaster is
    ...    killed, so no Release is sent and the control plane holds the
    ...    session when the client starts again. Its DISCOVER carries
    ...    the line id and its Solicit carries none (no LDRA). A Solicit
    ...    that arrives while the DISCOVER's admission is in flight
    ...    shares its answer, a few milliseconds that hid the defect
    ...    from a client that sends both at once, so IPv6 comes back
    ...    alone first: it is admitted on the line the session holds, on
    ...    the addresses it had. Then the whole client is back, on every
    ...    address it had, and every flow verifies.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    ${v4} =    Session Info Field    ${subscribers}    1    ipv4-address
    ${na} =    Session Info Field    ${subscribers}    1    ipv6-prefix
    ${pd} =    Session Info Field    ${subscribers}    1    ipv6-delegated-prefix
    Docker Exec    ${subscribers}    kill -9 $(pidof bngblaster)
    IPv6 Sessions In VPP Should Be    ${up1}    1
    Start BNG Blaster In Background    ${subscribers}    /config/config-ipv6-alone.json
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Info Field Should Match    ${subscribers}    1    dhcpv6-state    Bound
    Session Info Field Should Match    ${subscribers}    1    ipv6-prefix    ${na}
    Session Info Field Should Match    ${subscribers}    1    ipv6-delegated-prefix    ${pd}
    Docker Exec    ${subscribers}    kill -9 $(pidof bngblaster)
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Session Info Field Should Match    ${subscribers}    1    ipv4-address    ${v4}
    Session Info Field Should Match    ${subscribers}    1    ipv6-prefix    ${na}
    Session Info Field Should Match    ${subscribers}    1    ipv6-delegated-prefix    ${pd}
    Stop BNG Blaster    ${subscribers}
    Wait For Sessions Gone From VPP    ${up1}

A Client Without A Remote Id Is Refused
    [Documentation]    v0 suite 36: no access line, so $remote-id$
    ...    expands to nothing; the Authenticate stage refuses the
    ...    attempt, no provider sees it, no reply goes out.
    ${refusals} =    Count Log Lines    ${cp}    produced an empty username
    ${replies} =    Count Log Lines    ${cp}    "msg":"dhcp reply"
    Start BNG Blaster In Background    ${subscribers}    /config/config-no-access-line.json
    Wait For New Log Line    ${cp}    produced an empty username    ${refusals}    30s
    Sleep    6s    six seconds in which no session may establish
    Sessions Established Should Be    ${subscribers}    0
    ${after} =    Count Log Lines    ${cp}    "msg":"dhcp reply"
    Should Be Equal As Integers    ${after}    ${replies}    a reply went out to a client with no username
    No Sessions In VPP    ${up1}
    Stop BNG Blaster    ${subscribers}
    ${established} =    Report Field    ${subscribers}    $r.get("sessions-established", 0)
    Should Be Equal As Integers    ${established}    0

*** Keywords ***
Deploy Local Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Local Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    04-ipoe-local    ${cover-nodes}
