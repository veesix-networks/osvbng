# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       Product keywords over the CP and UP containers:
...                 attach, configuration over gNMI (ADR 0019),
...                 convergence (the digest audit, ADR 0010), resilience
...                 group state (ADR 0028), sessions in VPP, and the
...                 process kills the recovery matrix needs (ADR 0022).
...                 Every observation is the operational state tree over
...                 gNMI where the CP models the fact (ADR 0044 point
...                 11, the show-path checklist), a show on the
...                 osvbng-show origin for the dataplane's own counters,
...                 a log line the product writes where the fact is one
...                 transaction's outcome (per-event lines are debug,
...                 which every lab topology enables with -log-level
...                 debug and OSVBNG_LOG_LEVEL; a storm-shaped warning's
...                 repeats within its sample interval are debug too, so
...                 a count sees each one), or VPP's own CLI where the
...                 assertion is sub-second; nothing reaches into a
...                 process.
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            common.robot
Resource            gnmi.robot

*** Variables ***
${CONFIGURE_CP}         ${CURDIR}/lib/configure-cp.sh

*** Keywords ***
Wait For UP Attached
    [Arguments]    ${up}    ${timeout}=60s
    Wait For Log Line    ${up}    vpp punt attached    ${timeout}

Configure CP
    [Documentation]    One gNMI Set with a JSON document on the root,
    ...    the way an operator's controller commits (gnmic in the CP's
    ...    network namespace, loopback plaintext being the dev
    ...    exception). Returns rc and output so a suite can assert a
    ...    refusal.
    [Arguments]    ${cp}    ${file}
    ${result} =    Run Process    ${CONFIGURE_CP}    ${cp}    ${file}    stderr=STDOUT
    Log    ${result.stdout}
    RETURN    ${result.rc}    ${result.stdout}

Configure CP Should Succeed
    [Arguments]    ${cp}    ${file}
    ${rc}    ${output} =    Configure CP    ${cp}    ${file}
    Should Be Equal As Integers    ${rc}    0    gNMI Set refused: ${output}

Configure CP Acknowledging Should Succeed
    [Documentation]    The same Set with the impact acknowledgement (ADR
    ...    0022, CFG-45) for a change of that class: dataplane-restart
    ...    for a UP's launch settings (ADR 0048), which the CP stages.
    [Arguments]    ${cp}    ${file}    ${impact}
    ${result} =    Run Process    ${CONFIGURE_CP}    ${cp}    --acknowledge    ${impact}    ${file}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    acknowledged gNMI Set refused: ${result.stdout}

Delete CP Config Should Succeed
    [Documentation]    One gNMI Set deleting a configuration path.
    [Arguments]    ${cp}    ${path}
    ${result} =    Run Process    ${CONFIGURE_CP}    ${cp}    --delete    ${path}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    gNMI delete of ${path} refused: ${result.stdout}

Delete CP Config In One Commit Should Succeed
    [Documentation]    One gNMI Set deleting several paths, so one
    ...    commit: a user plane leaves a resilience group with the
    ...    group's port, which two commits cannot do, since a circuit's
    ...    port is in a group on every user plane that holds it (ADR
    ...    0149).
    [Arguments]    ${cp}    @{paths}
    ${result} =    Run Process    ${CONFIGURE_CP}    ${cp}    --delete    @{paths}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    gNMI delete of ${paths} refused: ${result.stdout}

Delete CP Config Acknowledging Should Succeed
    [Documentation]    The same delete with the impact acknowledgement,
    ...    for a path whose going drops sessions: a circuit (ADR 0110).
    [Arguments]    ${cp}    ${path}    ${impact}
    ${result} =    Run Process    ${CONFIGURE_CP}    ${cp}    --acknowledge    ${impact}    --delete    ${path}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    acknowledged gNMI delete of ${path} refused: ${result.stdout}

SRG Lifetime Counters
    [Documentation]    The group's counters bng_srg zeroes when it
    ...    creates the group (the virtual MAC's adds to and removals
    ...    from ports, the ARP Announcements sent), its circuit count
    ...    and its state, from the srg show: equal counters across a
    ...    change mean the group was changed in place, never deleted
    ...    and recreated.
    [Arguments]    ${cp}    ${logical_up}
    ${row} =    SRG Show Row    ${cp}    ${logical_up}
    RETURN    ${row}[interfaces]    ${row}[mac_adds]    ${row}[mac_removes]    ${row}[announced]    ${row}[active]

SRG Interfaces Should Be
    [Arguments]    ${cp}    ${logical_up}    ${expected}
    ${ifs}    ${adds}    ${removes}    ${announced}    ${active} =    SRG Lifetime Counters    ${cp}    ${logical_up}
    Should Be Equal As Integers    ${ifs}    ${expected}    the group on ${logical_up} spans ${ifs} circuits

A Circuit Joins And Leaves The Group In Place
    [Documentation]    ADR 0047 (rule 12) on a live group: a circuit
    ...    added to and then removed from one of the group's logical
    ...    ports changes the group's member set in bng_srg with the one
    ...    add over the existing group, on both members. On the active
    ...    member the virtual MAC never leaves the ports (no removal
    ...    and no re-add counted), the group is never recreated (its
    ...    announce count is not reset) and it stays active; the
    ...    backup's counters stand still too. Before 1.3 the driver
    ...    deleted and recreated the group, which dropped the MAC from
    ...    every port of the active group and cancelled its announce.
    [Arguments]    ${cp}    ${active}    ${backup}    ${add-file}    ${path}
    ${ifs}    ${adds}    ${removes}    ${announced}    ${state} =    SRG Lifetime Counters    ${cp}    ${active}
    Should Be True    ${state}    the group is not active on ${active}
    ${b-ifs}    ${b-adds}    ${b-removes}    ${b-announced}    ${b-state} =    SRG Lifetime Counters    ${cp}    ${backup}
    Configure CP Should Succeed    ${cp}    ${add-file}
    ${joined} =    Evaluate    ${ifs} + 1
    Wait Until Keyword Succeeds    60s    2s    SRG Interfaces Should Be    ${cp}    ${active}    ${joined}
    Wait Until Keyword Succeeds    60s    2s    SRG Interfaces Should Be    ${cp}    ${backup}    ${joined}
    Group Counters Should Be Unchanged    ${cp}    ${active}    ${adds}    ${removes}    ${announced}    ${True}
    Group Counters Should Be Unchanged    ${cp}    ${backup}    ${b-adds}    ${b-removes}    ${b-announced}    ${False}
    Delete CP Config Acknowledging Should Succeed    ${cp}    ${path}    entity-disruptive
    Wait Until Keyword Succeeds    60s    2s    SRG Interfaces Should Be    ${cp}    ${active}    ${ifs}
    Wait Until Keyword Succeeds    60s    2s    SRG Interfaces Should Be    ${cp}    ${backup}    ${ifs}
    Group Counters Should Be Unchanged    ${cp}    ${active}    ${adds}    ${removes}    ${announced}    ${True}
    Group Counters Should Be Unchanged    ${cp}    ${backup}    ${b-adds}    ${b-removes}    ${b-announced}    ${False}

Group Counters Should Be Unchanged
    [Arguments]    ${cp}    ${logical_up}    ${adds}    ${removes}    ${announced}    ${active}
    ${n-ifs}    ${n-adds}    ${n-removes}    ${n-announced}    ${n-active} =    SRG Lifetime Counters    ${cp}    ${logical_up}
    Should Be Equal As Integers    ${n-removes}    ${removes}    the virtual MAC left a port on ${logical_up}
    Should Be Equal As Integers    ${n-adds}    ${adds}    the virtual MAC was re-added on ${logical_up}
    Should Be Equal As Integers    ${n-announced}    ${announced}    the group was recreated on ${logical_up} (announce count reset)
    Should Be Equal    ${n-active}    ${active}    the group's state moved on ${logical_up}

Wait For Audit Clean
    [Documentation]    Convergence is the digest audit coming back
    ...    clean for the UP, not a sync ack: the full sync sends
    ...    entities in map order and a circuit refused ahead of its
    ...    loopback converges through the agent's retry a moment later.
    [Arguments]    ${cp}    ${logical_up}    ${timeout}=90s
    Wait For Log Line    ${cp}    "msg":"audit clean"    ${timeout}    "logical_up":"${logical_up}"

Wait For New Audit Clean
    [Arguments]    ${cp}    ${previous}    ${timeout}=90s
    Wait For New Log Line    ${cp}    "msg":"audit clean"    ${previous}    ${timeout}

Wait For Component Converged
    [Arguments]    ${cp}    ${component}    ${generation}    ${timeout}=30s
    Wait For Log Line    ${cp}    "msg":"component converged","component":"${component}","generation":${generation}    ${timeout}

SRG State
    [Documentation]    The member's last reported group state as the
    ...    tree models it (OS-27, ADR 0044 point 6): the member's
    ...    operational-state, ACTIVE or BACKUP, empty before its first
    ...    report.
    [Arguments]    ${cp}    ${logical_up}    ${srg}=srg-1
    ${state} =    Member Leaf    ${cp}    ${logical_up}    operational-state    ${srg}
    RETURN    ${state}

SRG State Should Be
    [Arguments]    ${cp}    ${logical_up}    ${expected}    ${srg}=srg-1
    ${state} =    SRG State    ${cp}    ${logical_up}    ${srg}
    Should Be Equal    ${state}    ${expected}    ${logical_up} reports "${state}" for ${srg}

Wait For SRG State
    [Arguments]    ${cp}    ${logical_up}    ${expected}    ${timeout}=30s    ${srg}=srg-1
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    SRG State Should Be    ${cp}    ${logical_up}    ${expected}    ${srg}

Member Condition Should Be
    [Arguments]    ${cp}    ${logical_up}    ${expected}    ${srg}=srg-1
    ${condition} =    Member Leaf    ${cp}    ${logical_up}    condition    ${srg}
    Should Be Equal    ${condition}    ${expected}    ${logical_up} reports condition "${condition}" for ${srg}

Wait For Member Ready
    [Documentation]    The member says it is ready for the group (ADR
    ...    0066, TR-459 6.9.18): its condition is UP, not NOT_READY,
    ...    which it reports while a network instance of the group's
    ...    prefixes has not converged or its dataplane is still
    ...    restoring. The Promoter and the Balancer read the same
    ...    leaf; an operator who moves a group by hand reads it first,
    ...    and so does a case that does.
    [Arguments]    ${cp}    ${logical_up}    ${timeout}=60s    ${srg}=srg-1
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Member Condition Should Be    ${cp}    ${logical_up}    UP    ${srg}

VPP Interface
    [Documentation]    One interface's row of "show interface": its
    ...    admin state (up, down) and its L3 MTU, the first of VPP's
    ...    L3/IP4/IP6/MPLS column.
    [Arguments]    ${up}    ${name}
    ${out} =    Execute VPP Command    ${up}    show interface ${name}
    ${line} =    Get Lines Matching Regexp    ${out}    ^${name}\\s    partial_match=True
    Should Not Be Empty    ${line}    no interface ${name} on ${up}: ${out}
    @{fields} =    Split String    ${line}
    ${mtu} =    Fetch From Left    ${fields}[3]    /
    ${row} =    Create Dictionary    state=${fields}[2]    mtu=${mtu}
    RETURN    ${row}

Mirror MTU
    [Documentation]    The MTU of a linux-cp tap in the UP's dataplane
    ...    namespace, where the routing stack reads it (ADR 0038).
    [Arguments]    ${up}    ${device}
    ${out} =    Docker Exec Should Succeed    ${up}    ip -n dataplane -o link show ${device}
    ${mtu} =    Evaluate    __import__('re').search(r' mtu (\\d+) ', $out).group(1)
    RETURN    ${mtu}

FIB Table
    [Documentation]    One IPv4 table of "show ip fib": the default
    ...    table (ipv4-VRF:0) when no VRF is named, else the table the
    ...    driver created for the contract VRF id, whose VPP name
    ...    carries that id. Everything after the next table's header
    ...    is cut off.
    [Arguments]    ${up}    ${vrf}=${EMPTY}    ${family}=ip
    ${all} =    Execute VPP Command    ${up}    show ${family} fib
    ${default} =    Set Variable If    '${family}' == 'ip6'    ipv6-VRF:0,    ipv4-VRF:0,
    ${header} =    Set Variable If    '${vrf}' == ''    ${default}    vrf:${vrf}, fib_index
    ${rc}    ${table} =    Run And Return Rc And Output
    ...    printf '%s\\n' '${all}' | awk -v h='${header}' 'index($0, "fib_index") {p = index($0, h) > 0} p'
    RETURN    ${table}

Framed Route Should Be In FIB
    [Documentation]    The prefix is an entry of the member's table that
    ...    resolves to a session plugin's DPO, the subscriber as its
    ...    next hop (ADR 0038 point 4; research/framed-route.md FR-7):
    ...    "show ip fib <prefix>" prints the longest match, so the
    ...    entry's own line is required, not a cover's.
    [Arguments]    ${up}    ${prefix}    ${plugin}=bng-pppoe-session    ${family}=ip
    ${out} =    Execute VPP Command    ${up}    show ${family} fib ${prefix}
    Should Contain    ${out}    ${prefix}    the FIB of ${up} has no entry for ${prefix}: ${out}
    Should Contain    ${out}    ${plugin}:    ${prefix} on ${up} resolves to no session: ${out}

Framed Route Should Be Absent From FIB
    [Arguments]    ${up}    ${prefix}    ${family}=ip
    ${out} =    Execute VPP Command    ${up}    show ${family} fib ${prefix}
    Should Not Contain    ${out}    ${prefix}    ${prefix} is still in the FIB of ${up}: ${out}

Punts Through
    [Documentation]    Frames the CP received from one logical UP; the
    ...    UP itself logs nothing per punt, the CP's "punt" line names
    ...    the member it came through (R-108: a backup punts nothing).
    ...    The line is debug (design/cp-performance-and-logging.md
    ...    logging rule 3): every lab topology runs the CP at
    ...    -log-level debug for it and its per-event siblings.
    [Arguments]    ${cp}    ${logical_up}
    ${rc}    ${count} =    Run And Return Rc And Output
    ...    docker logs ${cp} 2>&1 | grep -F -- '"msg":"punt"' | grep -cF -- '"logical_up":"${logical_up}"' || true
    RETURN    ${count}

Punts Through Exceed
    [Arguments]    ${cp}    ${logical_up}    ${previous}
    ${count} =    Punts Through    ${cp}    ${logical_up}
    Should Be True    ${count} > ${previous}    nothing punted through ${logical_up} (still ${count})

Sessions In VPP
    [Documentation]    Programmed IPoE subscribers: the sessions
    ...    bng_ipoe holds (ADR 0036), each printed with its address and
    ...    its table's id and name. The pool is 10.1.1.0/24 unless the
    ...    suite names another prefix (the first three octets); the
    ...    table is the default one unless the suite names a VRF (the
    ...    UP's table name carries the contract id).
    [Arguments]    ${up}    ${prefix}=10.1.1    ${vrf}=${EMPTY}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${pattern} =    Replace String    ${prefix}    .    \\.
    ${table} =    Set Variable If    '${vrf}' == ''    ipv4-VRF:0    osvbng:vrf:${vrf}
    # A dual-stack session prints its IPv6 address and delegated prefix
    # between the IPv4 address and the table (ADR 0042 point 1).
    ${sessions} =    Get Regexp Matches    ${out}    client \\S+ (${pattern}\\.\\d+)[^\\n]*? vrf \\d+ \\(${table}\\)    1
    ${n} =    Get Length    ${sessions}
    RETURN    ${n}

IPv6 Sessions In VPP
    [Documentation]    Programmed IPoE subscribers holding an IA_NA
    ...    address inside the prefix (the first hextets, 2001:db8:2
    ...    unless the suite names another) and, with ${pd}, a delegated
    ...    prefix (ADR 0042 point 1).
    [Arguments]    ${up}    ${prefix}=2001:db8:2    ${pd}=${True}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${pattern} =    Set Variable If    ${pd}    client \\S+ [^\\n]*?(${prefix}:[0-9a-f:]+) pd [0-9a-f:]+/\\d+ vrf    client \\S+ [^\\n]*?(${prefix}:[0-9a-f:]+)[^\\n]* vrf
    ${sessions} =    Get Regexp Matches    ${out}    ${pattern}    1
    ${n} =    Get Length    ${sessions}
    RETURN    ${n}

IPv6 Sessions In VPP Should Be
    [Arguments]    ${up}    ${expected}    ${prefix}=2001:db8:2    ${pd}=${True}
    ${n} =    IPv6 Sessions In VPP    ${up}    ${prefix}    ${pd}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} has ${n} of ${expected} IPv6 sessions programmed

Wait For IPv6 Sessions In VPP
    [Arguments]    ${up}    ${expected}    ${timeout}=45s    ${prefix}=2001:db8:2    ${pd}=${True}
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    IPv6 Sessions In VPP Should Be    ${up}    ${expected}    ${prefix}    ${pd}

Wait For IPv6 Sessions Gone From VPP
    [Arguments]    ${up}    ${timeout}=30s    ${prefix}=2001:db8:2    ${pd}=${True}
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    IPv6 Sessions In VPP Should Be    ${up}    0    ${prefix}    ${pd}

IPoE Session Counters In VPP
    [Documentation]    bng_ipoe's rx and tx packet counters of the
    ...    session at one address, as its CLI prints them.
    [Arguments]    ${up}    ${address}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${pattern} =    Replace String    ${address}    .    \\.
    ${m} =    Get Regexp Matches    ${out}    client \\S+ ${pattern} .*\\n.*\\n(?:\\s+framed[^\\n]*\\n)?\\s+rx (\\d+) packets \\d+ bytes, tx (\\d+) packets    1    2
    Should Not Be Empty    ${m}    no bng_ipoe session at ${address}: ${out}
    RETURN    ${m}[0][0]    ${m}[0][1]

VPP Node Error Count
    [Documentation]    The count of one error or info counter of a node
    ...    from the errors show (OS-39, ADR 0044 point 5): the reason as
    ...    the stats segment names it (a bng plugin node's short error
    ...    name such as "no_session", a legacy node's description text
    ...    such as "l3 mac mismatch"; never truncated), the workers
    ...    summed, 0 while the node has counted nothing (a zero row is
    ...    omitted as "show errors" omits it).
    [Arguments]    ${cp}    ${logical_up}    ${node}    ${reason}
    ${rows} =    Show    ${cp}    errors    ${logical_up}
    # Spliced as text (a Robot variable is not visible inside the
    # generator), triple-quoted because a reason may hold an
    # apostrophe ("source is not the session's").
    ${n} =    Evaluate    sum(int(r['count']) for r in $rows if r['node'] == '''${node}''' and r['reason'] == '''${reason}''')
    RETURN    ${n}

Node Error Count Exceeds
    [Arguments]    ${cp}    ${logical_up}    ${node}    ${reason}    ${previous}
    ${n} =    VPP Node Error Count    ${cp}    ${logical_up}    ${node}    ${reason}
    Should Be True    ${n} > ${previous}    ${node} "${reason}" did not move (still ${n})

DHCPv4 Releases Counted
    [Documentation]    The CP's cumulative count of DHCPv4 RELEASEs it
    ...    handled (the ipoe frontend's counters), 0 before the first.
    [Arguments]    ${cp}
    ${n} =    State Leaf Or Empty    ${cp}    /subscriber-management/ipoe/statistics/state/counters/dhcpv4-releases
    ${n} =    Set Variable If    '${n}' == ''    0    ${n}
    RETURN    ${n}

UP Punt Queue Should Not Have Shed
    [Documentation]    The UP's punt queue between its dataplane and
    ...    the CPRi stream shed nothing (the punt show, vbng #301; ADR
    ...    0010): every frame the ring handed the UP reached the CP.
    ...    Returns the show for the log; its high-water mark is what
    ...    punt-queue is sized from.
    [Arguments]    ${cp}    ${logical_up}
    ${punt} =    Show    ${cp}    punt    ${logical_up}
    Should Be Equal As Integers    ${punt}[queue_drops]    0
    ...    ${logical_up} shed ${punt}[queue_drops] punted frames (high water ${punt}[queue_high_water] of ${punt}[queue_capacity])
    RETURN    ${punt}

Sessions In VPP Should Be
    [Arguments]    ${up}    ${expected}    ${prefix}=10.1.1    ${vrf}=${EMPTY}
    ${n} =    Sessions In VPP    ${up}    ${prefix}    ${vrf}
    Should Be True    ${n} >= ${expected}    ${up} has ${n} of ${expected} sessions programmed

Wait For Sessions In VPP
    [Arguments]    ${up}    ${expected}    ${timeout}=45s    ${prefix}=10.1.1    ${vrf}=${EMPTY}
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Sessions In VPP Should Be    ${up}    ${expected}    ${prefix}    ${vrf}

Wait For Address In VPP
    [Documentation]    bng_ipoe holds a session for the address: what a
    ...    scripted client waits for where rfc2131 3.1 step 5 has a real
    ...    one ARP-check its address before use. Until then bng_ipoe's
    ...    filter drops IPv4 from it (no session for the source).
    [Arguments]    ${up}    ${address}    ${timeout}=10s
    Wait Until Keyword Succeeds    ${timeout}    0.2s
    ...    Address Should Be In VPP    ${up}    ${address}

Address Should Be In VPP
    [Arguments]    ${up}    ${address}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    Should Contain    ${out}    ${SPACE}${address}${SPACE}    no bng_ipoe session for ${address} on ${up}

Wait For Sessions Gone From VPP
    [Arguments]    ${up}    ${timeout}=30s    ${prefix}=10.1.1
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    No Sessions In VPP    ${up}    ${prefix}

No Sessions In VPP
    [Arguments]    ${up}    ${prefix}=10.1.1
    ${n} =    Sessions In VPP    ${up}    ${prefix}
    Should Be Equal As Integers    ${n}    0    ${up} still has ${n} sessions

PPPoE Sessions In VPP
    [Documentation]    Sessions bng_pppoe holds, from its own CLI
    ...    ("N session(s), ..." heads the listing; `summary` is that
    ...    line alone, so a poll never walks the sessions with the
    ...    workers stopped).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions summary
    ${n} =    Get Regexp Matches    ${out}    (\\d+) session\\(s\\)    1
    Should Not Be Empty    ${n}    bng_pppoe did not answer: ${out}
    RETURN    ${n}[0]

PPPoE Sessions In VPP Should Be
    [Arguments]    ${up}    ${expected}
    ${n} =    PPPoE Sessions In VPP    ${up}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} pppoe sessions, want ${expected}

Wait For PPPoE Sessions In VPP
    [Arguments]    ${up}    ${expected}    ${timeout}=45s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    PPPoE Sessions In VPP Should Be    ${up}    ${expected}

No PPPoE Sessions In VPP
    [Arguments]    ${up}
    PPPoE Sessions In VPP Should Be    ${up}    0

Wait For PPPoE Sessions Gone From VPP
    [Arguments]    ${up}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    No PPPoE Sessions In VPP    ${up}

Backup Gate Should Hold
    [Documentation]    ADR 0083: the member sends no frame from this
    ...    virtual MAC, on the port and on its circuits (bng_srg's gate
    ...    lists the MAC on at least one interface).
    [Arguments]    ${up}    ${mac}
    ${out} =    Execute VPP Command    ${up}    show bng srg gate
    Should Contain    ${out}    ${mac}    ${up} does not gate ${mac}: ${out}    ignore_case=True

Backup Gate Should Be Empty
    [Documentation]    ADR 0083: no group is backup on the member, so
    ...    the gate's feature is on no interface and costs nothing.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng srg gate
    Should Contain    ${out}    no interface gated    ${up} still gates: ${out}

Backup Gate Drops In VPP
    [Documentation]    Frames the member's gate has dropped for being
    ...    sourced from a backup group's virtual MAC, the workers summed;
    ...    0 while it has dropped none.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show errors
    ${rows} =    Get Regexp Matches    ${out}    (?m)^\\s*(\\d+)\\s+bng-srg-backup-gate\\s+dropped    1
    ${n} =    Evaluate    sum(int(r) for r in $rows)
    RETURN    ${n}

PPPoE Echoes Flow In VPP
    [Documentation]    The echo offload at work (ADR 0032 point 7): the
    ...    plugin answered at least one of the client's Echo-Requests
    ...    and has sent at least one of its own, with nothing missed.
    [Arguments]    ${up}
    ${errors} =    Execute VPP Command    ${up}    show errors
    Should Match Regexp    ${errors}    [1-9]\\d*\\s+bng-pppoe-input\\s+Echo-Requests answered    no Echo-Request answered in the dataplane
    ${sessions} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    Should Match Regexp    ${sessions}    missed 0, [1-9]\\d* sent    no Echo-Request generated, or misses counted

PPPoE Echo Requests Sent
    [Documentation]    Echo-Requests the plugin generated for its
    ...    session (the suites hold one PPPoE session per member); the
    ...    count a backup member must not move (ADR 0032 point 8).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${n} =    Get Regexp Matches    ${out}    missed \\d+(?: TIMED OUT)?, (\\d+) sent    1
    Should Not Be Empty    ${n}    no echo offload line on ${up}: ${out}
    RETURN    ${n}[0]

PPPoE Echo Requests Sent Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    PPPoE Echo Requests Sent    ${up}
    Should Be True    ${n} > ${previous}    ${up} generated no Echo-Request (still ${n})

PPPoE Echo Requests Answered
    [Documentation]    The input node's "Echo-Requests answered"
    ...    counter from the errors show, 0 while the node has counted
    ...    nothing.
    [Arguments]    ${cp}    ${logical_up}
    ${count} =    VPP Node Error Count    ${cp}    ${logical_up}    bng-pppoe-input    echo_replied
    RETURN    ${count}

PPPoE Backup Gate Should Be
    [Documentation]    The per-group gate of ADR 0034 point 4 as ADR
    ...    0065 point 4 keys it, as the plugin shows it: "<group>
    ...    backup" per marked group, or "no group marked backup".
    [Arguments]    ${up}    ${expected}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe groups
    Should Contain    ${out}    ${expected}    ${up} gate: ${out}

Wait For PPPoE Backup Gate
    [Arguments]    ${up}    ${expected}    ${timeout}=20s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    PPPoE Backup Gate Should Be    ${up}    ${expected}

PPPoE Keepalive Events Sent
    [Documentation]    Keepalive timeouts the plugin reported to the
    ...    agent (ADR 0034 point 3), from the listing's header.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${n} =    Get Regexp Matches    ${out}    (\\d+) keepalive events sent    1
    Should Not Be Empty    ${n}    bng_pppoe did not answer: ${out}
    RETURN    ${n}[0]

PPPoE Session Magics
    [Documentation]    The tx and rx magic the plugin holds for its
    ...    session: what a restored CP must re-assert unchanged (PP-87,
    ...    RS-5).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${m} =    Get Regexp Matches    ${out}    tx-magic 0x[0-9a-f]+ rx-magic 0x[0-9a-f]+
    Should Not Be Empty    ${m}    no echo offload on ${up}: ${out}
    RETURN    ${m}[0]

PPPoE Session RX Packets
    [Documentation]    Upstream packets the plugin decapsulated for its
    ...    session (the per-session counter ADR 0034 point 1 names).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${n} =    Get Regexp Matches    ${out}    rx (\\d+) packets    1
    Should Not Be Empty    ${n}    no session on ${up}: ${out}
    RETURN    ${n}[0]

PPPoE Session RX Packets Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    PPPoE Session RX Packets    ${up}
    Should Be True    ${n} > ${previous}    ${up} decapsulated nothing yet (still ${n})

PPPoE Activation Echoes Sent
    [Documentation]    Echo-Requests the plugin sent as a port's
    ...    activation announce (ADR 0035), from the listing's header.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${n} =    Get Regexp Matches    ${out}    (\\d+) activation echoes sent    1
    Should Not Be Empty    ${n}    bng_pppoe did not answer: ${out}
    RETURN    ${n}[0]

SRG Group In VPP
    [Documentation]    bng_srg's own row for a group: its state as the
    ...    plugin holds it, the ARP Announcements and the unsolicited
    ...    NAs it has sent (ADR 0037, ADR 0041 point 6), from "show bng
    ...    srg" (Name, MAC, State, IFs, GWs, ARP replied, ARP backup, NA
    ...    replied, NA backup, Announced, NA sent, Pending, Skipped,
    ...    Dropped).
    [Arguments]    ${up}    ${srg}=srg-1
    ${out} =    Execute VPP Command    ${up}    show bng srg
    ${m} =    Get Regexp Matches    ${out}    ${srg}\\s+\\S+\\s+(active|backup)\\s+\\d+\\s+\\d+\\s+\\d+\\s+\\d+\\s+(\\d+)\\s+(\\d+)\\s+(\\d+)\\s+(\\d+)\\s+(\\d+)    1    2    3    4    5    6
    Should Not Be Empty    ${m}    no group ${srg} in bng_srg on ${up}: ${out}
    RETURN    ${m}[0][0]    ${m}[0][3]    ${m}[0][5]    ${m}[0][4]    ${m}[0][1]    ${m}[0][2]

SRG State In VPP Should Be
    [Documentation]    The group's state as bng_srg holds it, read from
    ...    its CLI: the sub-second activation cases poll this (a gnmic
    ...    run is seconds); the srg show below is the same row for every
    ...    other reader.
    [Arguments]    ${up}    ${expected}
    ${state}    ${announced}    ${pending}    ${na}    ${na-replied}    ${na-backup} =    SRG Group In VPP    ${up}
    Should Be Equal    ${state}    ${expected}    bng_srg on ${up} holds the group ${state}

SRG Show Row
    [Documentation]    bng_srg's row for the group as the srg show
    ...    passes it through (OS-39, ADR 0044 point 5): name,
    ...    virtual_mac, active, interfaces, gateways and the plugin's
    ...    counters.
    [Arguments]    ${cp}    ${logical_up}    ${srg}=srg-1
    ${rows} =    Show    ${cp}    srg    ${logical_up}
    ${row} =    Show Rows Matching    ${rows}    name    ${srg}
    Should Not Be Empty    ${row}    no group ${srg} in the srg show of ${logical_up}: ${rows}
    RETURN    ${row}[0]

SRG Show State Should Be
    [Arguments]    ${cp}    ${logical_up}    ${expected}
    ${row} =    SRG Show Row    ${cp}    ${logical_up}
    ${state} =    Set Variable If    ${row}[active]    active    backup
    Should Be Equal    ${state}    ${expected}    bng_srg on ${logical_up} holds the group ${state}

SRG Announced In VPP
    [Arguments]    ${up}
    ${state}    ${announced}    ${pending}    ${na}    ${na-replied}    ${na-backup} =    SRG Group In VPP    ${up}
    RETURN    ${announced}

SRG NA Sent In VPP
    [Documentation]    The unsolicited NAs the activation announce sent
    ...    (ADR 0041 point 6).
    [Arguments]    ${up}
    ${state}    ${announced}    ${pending}    ${na}    ${na-replied}    ${na-backup} =    SRG Group In VPP    ${up}
    RETURN    ${na}

SRG NA Replied In VPP
    [Documentation]    The gateway NS the NA responder answered and the
    ...    ones it dropped while backup (TR-459 6.2.2).
    [Arguments]    ${up}
    ${state}    ${announced}    ${pending}    ${na}    ${na-replied}    ${na-backup} =    SRG Group In VPP    ${up}
    RETURN    ${na-replied}    ${na-backup}

NA Announcement Times In Capture
    [Documentation]    The epoch times of every unsolicited NA of a
    ...    gateway address from the virtual MAC to all-nodes in a bridge
    ...    capture (ADR 0041 point 6), as tcpdump prints it: "neighbor
    ...    advertisement, tgt is <address>".
    [Arguments]    ${capture}    ${vmac}    ${address}
    ${times} =    Get Regexp Matches    ${capture}    (\\d+\\.\\d+) ${vmac} > 33:33:00:00:00:01.*neighbor advertisement, tgt is ${address},    1
    RETURN    ${times}

RA Times In Capture
    [Documentation]    The epoch times of every Router Advertisement from
    ...    the virtual MAC to all-nodes in a bridge capture (ADR 0041
    ...    point 1).
    [Arguments]    ${capture}    ${vmac}
    ${times} =    Get Regexp Matches    ${capture}    (\\d+\\.\\d+) ${vmac} > 33:33:00:00:00:01.*router advertisement    1
    RETURN    ${times}

IPoE Sessions RX6 Packets
    [Documentation]    Upstream IPv6 packets bng_ipoe counted for every
    ...    session on the member (ADR 0042 point 5), summed.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${m} =    Get Regexp Matches    ${out}    rx6 (\\d+) packets    1
    Should Not Be Empty    ${m}    no bng_ipoe session on ${up}: ${out}
    ${n} =    Evaluate    sum(int(x) for x in ${m})
    RETURN    ${n}

IPoE Session RX6 Packets In VPP
    [Documentation]    bng_ipoe's upstream IPv6 packet counter of the one
    ...    session holding an IA_NA address, so a case with other
    ...    sessions forwarding IPv6 can still say this one stood still.
    [Arguments]    ${up}    ${address6}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${m} =    Get Regexp Matches    ${out}    client \\S+ [^\\n]*?${address6} [^\\n]*\\n[^\\n]*\\n(?:\\s+framed[^\\n]*\\n)?[^\\n]*\\n\\s+rx6 (\\d+) packets    1
    Should Not Be Empty    ${m}    no bng_ipoe session at ${address6}: ${out}
    RETURN    ${m}[0]

IPoE Sessions RX6 Packets Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    IPoE Sessions RX6 Packets    ${up}
    Should Be True    ${n} > ${previous}    ${up} forwarded no IPv6 upstream yet (still ${n})

IPoE Session RX6 Packets Of
    [Documentation]    bng_ipoe's upstream IPv6 packet counter of the
    ...    session of one client MAC.
    [Arguments]    ${up}    ${mac}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${m} =    Evaluate    [re.search(r"rx6 (\\d+) packets", b) for b in re.split(r"\\n(?=\\[\\d+\\] client )", $out) if "client ${mac} " in b]    modules=re
    Should Not Be Empty    ${m}    no bng_ipoe session of ${mac}: ${out}
    RETURN    ${m[0].group(1)}

IPoE Session RX6 Packets Of Should Be
    [Arguments]    ${up}    ${mac}    ${expected}
    ${n} =    IPoE Session RX6 Packets Of    ${up}    ${mac}
    Should Be True    ${n} == ${expected}    ${mac} counted ${n} IPv6 packets upstream, want ${expected}

SLAAC Link Should Be In VPP
    [Documentation]    bng_srg prints the RA link of an IPoE subscriber
    ...    as "ether" and its MAC.
    [Arguments]    ${up}    ${mac}
    ${out} =    Execute VPP Command    ${up}    show bng srg ra
    Should Contain    ${out}    ether ${mac}    no RA link for ${mac}: ${out}

SLAAC Link Should Not Be In VPP
    [Arguments]    ${up}    ${mac}
    ${out} =    Execute VPP Command    ${up}    show bng srg ra
    Should Not Contain    ${out}    ether ${mac}    an RA link for ${mac} remains: ${out}

SLAAC Link Probe Counts
    [Documentation]    The neighbour probe of one subscriber's RA link
    ...    as bng_srg counts it on a member (ADR 0105 point 4): the
    ...    probes sent, the intervals missed, and the misses in a row.
    [Arguments]    ${up}    ${mac}
    ${out} =    Execute VPP Command    ${up}    show bng srg ra
    ${m} =    Evaluate    re.search(r"ether ${mac} .*\\n\\s+probe \\S+ every \\d+s, (\\d+) sent, (\\d+) missed, (\\d+) of \\d+ in a row", $out)    modules=re
    Should Not Be Equal    ${m}    ${None}    no probed RA link for ${mac} on ${up}: ${out}
    RETURN    ${{ int($m.group(1)) }}    ${{ int($m.group(2)) }}    ${{ int($m.group(3)) }}

Stage IPv6 Session In VPP
    [Documentation]    A static IPv6 session and its RA listener on a
    ...    member through the plugins' CLI, the control plane's own
    ...    entity being step 6 part 2's (design/dhcpv6-ipoe.md, "The
    ...    lab"): the IA_NA address, the delegated prefix and the
    ...    client's link-local on the untagged circuit (the port itself)
    ...    with the group's virtual MAC as the local MAC.
    [Arguments]    ${up}    ${mac}    ${ll}    ${address}    ${prefix}    ${vmac}    ${interface}=host-eth1
    ${out} =    Execute VPP Command    ${up}    bng_ipoe session interface ${interface} client-ip6 ${address} delegated-prefix ${prefix} link-local ${ll} client-mac ${mac} local-mac ${vmac}
    Should Contain    ${out}    session    staging the session on ${up}: ${out}
    ${out} =    Execute VPP Command    ${up}    bng srg ra-listener ${interface} mac ${mac} ll ${ll}
    Should Not Contain    ${out}    bng_srg:    staging the listener on ${up}: ${out}

ARP Announcement Times In Capture
    [Documentation]    The epoch times of every rfc5227 ARP Announcement
    ...    of the gateway from the virtual MAC in a bridge capture (ADR
    ...    0037 point 1): an ARP Request to broadcast whose sender and
    ...    target protocol address are both the gateway, which tcpdump
    ...    prints as "Request who-has <gw> tell <gw>" with no target
    ...    hardware address because it is zero. A subscriber's own
    ...    query ("tell <subscriber>") and a reply never match.
    [Arguments]    ${capture}    ${vmac}    ${gateway}
    ${pattern} =    Replace String    ${gateway}    .    \\.
    ${times} =    Get Regexp Matches    ${capture}    (\\d+\\.\\d+) ${vmac} > ff:ff:ff:ff:ff:ff.*Request who-has ${pattern} tell ${pattern}    1
    RETURN    ${times}

IPoE Sessions RX Packets
    [Documentation]    Upstream packets bng_ipoe counted for every
    ...    session on the member (ADR 0036 point 1), summed.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${m} =    Get Regexp Matches    ${out}    rx (\\d+) packets    1
    Should Not Be Empty    ${m}    no bng_ipoe session on ${up}: ${out}
    ${n} =    Evaluate    sum(int(x) for x in ${m})
    RETURN    ${n}

IPoE Sessions RX Packets Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    IPoE Sessions RX Packets    ${up}
    Should Be True    ${n} > ${previous}    ${up} forwarded no upstream yet (still ${n})

Circuit Should Exist In VPP
    [Documentation]    The tagged circuits' sub-interfaces sit on the
    ...    access port; their presence is the circuit kept.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show interface
    Should Match Regexp    ${out}    host-eth1\\.\\d+    no circuit sub-interface on ${up}

Access RX Frames
    [Documentation]    Frames received on the access port, parent
    ...    counter (VPP counts the sub-interfaces' frames there too).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show interface
    ${rc}    ${n} =    Run And Return Rc And Output
    ...    printf '%s\\n' '${out}' | awk '/^[^ ]/ {iface=$1} /rx packets/ && iface=="host-eth1" {print $NF}'
    RETURN    ${n}

VPP PID
    [Arguments]    ${up}
    ${rc}    ${pid} =    Docker Exec    ${up}    pgrep -x vpp_main || pgrep -x vpp
    RETURN    ${pid}

VPP Thread CPU
    [Documentation]    The CPU a VPP thread is pinned to, the lcore
    ...    column of `show threads`, which follows the scheduling
    ...    priority in parentheses on the thread's row whether or not
    ...    the type column is empty (vpp_main's is).
    [Arguments]    ${up}    ${thread}
    ${out} =    Execute VPP Command    ${up}    show threads
    ${m} =    Get Regexp Matches    ${out}    (?m)^\\d+\\s+${thread}\\s.*?\\(\\d+\\)\\s+(\\d+)    1
    Should Not Be Empty    ${m}    no ${thread} row in show threads on ${up}: ${out}
    RETURN    ${m}[0]

Process CPUs
    [Documentation]    The CPU list a process on the UP may run on, read
    ...    from the kernel for the oldest process of that exact name.
    [Arguments]    ${up}    ${name}
    ${out} =    Docker Exec Should Succeed    ${up}
    ...    grep Cpus_allowed_list /proc/$(pgrep -o -x ${name})/status
    ${cpus} =    Fetch From Right    ${out}    :
    RETURN    ${cpus.strip()}

Kill VPP
    [Documentation]    SIGKILL, the hard case: the driver relaunches
    ...    and reprograms from the mirror (intended-state-and-
    ...    recovery.md).
    [Arguments]    ${up}
    Docker Exec    ${up}    pkill -9 -x vpp_main || pkill -9 -x vpp

Kill Agent
    [Arguments]    ${up}
    Docker Exec Should Succeed    ${up}    pkill -x osvbng-up

Wait For New Dataplane Epoch
    [Arguments]    ${up}    ${previous}    ${timeout}=90s
    Wait For New Log Line    ${up}    dataplane epoch started    ${previous}    ${timeout}

Group Claims
    [Documentation]    How often a member has claimed a group so far: its
    ...    status reports to the CP with the group ACTIVE (the CP's "up
    ...    status" line, logged at debug) and its announces of the group
    ...    after a dataplane restart. Taken once the member is stopped,
    ...    it is the count its return must not add to.
    [Arguments]    ${cp}    ${up}    ${logical_up}    ${srg}
    ${reports} =    Count Log Lines    ${cp}    "logical_up":"${logical_up}"    ${srg}=ACTIVE/
    ${announces} =    Count Log Lines    ${up}    "msg":"srg announced after the dataplane restart"    "srg":"${srg}"
    RETURN    ${reports}    ${announces}

Member Returned Without Claiming The Group
    [Documentation]    RSV-26 (vbng #495): a member that returns after
    ...    its group was promoted away takes the group's state from the
    ...    CP's sync, not from its mirror. It reports the group backup,
    ...    and since the counts of Group Claims it has never reported it
    ...    ACTIVE and never announced its virtual MAC.
    [Arguments]    ${cp}    ${up}    ${logical_up}    ${srg}    ${reports}    ${announces}
    Wait For SRG State    ${cp}    ${logical_up}    BACKUP    90s    srg=${srg}
    ${reports_now}    ${announces_now} =    Group Claims    ${cp}    ${up}    ${logical_up}    ${srg}
    Should Be Equal As Integers    ${reports_now}    ${reports}
    ...    ${logical_up} reported ${srg} ACTIVE on its return
    Should Be Equal As Integers    ${announces_now}    ${announces}
    ...    ${up} announced ${srg} on its return

Stop CP
    [Arguments]    ${cp}
    ${rc}    ${out} =    Run And Return Rc And Output    docker stop ${cp}
    Should Be Equal As Integers    ${rc}    0    ${out}

Start CP
    [Arguments]    ${cp}
    ${rc}    ${out} =    Run And Return Rc And Output    docker start ${cp}
    Should Be Equal As Integers    ${rc}    0    ${out}

Restart CP
    [Arguments]    ${cp}
    ${rc}    ${out} =    Run And Return Rc And Output    docker restart ${cp}
    Should Be Equal As Integers    ${rc}    0    ${out}

Restart CP As A Later Release That Reads The Kept Requests
    [Documentation]    ADR 0128 point 5: the CP restarts as a build
    ...    whose restore reads fields of every session's kept request
    ...    that no release reads, and logs one "request probe" line a
    ...    session (tests/lib/request-probe.sh). Returns the count of
    ...    those lines before the restart.
    [Arguments]    ${cp}
    ${probes} =    Count Log Lines    ${cp}    "msg":"request probe"
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    ${rc}    ${out} =    Run And Return Rc And Output    ${CURDIR}/lib/request-probe.sh in ${cp}
    Should Be Equal As Integers    ${rc}    0    ${out}
    Start CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restores}    60s
    RETURN    ${probes}

Restart CP As The Release Under Test
    [Documentation]    Undoes the keyword above: the binary it replaced
    ...    goes back and the CP restores from its journal again.
    [Arguments]    ${cp}
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    ${rc}    ${out} =    Run And Return Rc And Output    ${CURDIR}/lib/request-probe.sh out ${cp}
    Should Be Equal As Integers    ${rc}    0    ${out}
    IF    $out == 'none'    RETURN
    Start CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restores}    60s

The Probe Read From Every Session
    [Documentation]    The lines the later release logged after the
    ...    count taken before it started, one a session, each holding
    ...    what it read (the JSON's field and a value it must contain).
    [Arguments]    ${cp}    ${before}    ${sessions}    ${field}    ${contains}
    ${rc}    ${lines} =    Run And Return Rc And Output
    ...    docker logs ${cp} 2>&1 | grep -F '"msg":"request probe"' | tail -n +$((${before} + 1)) | grep -F '"${field}":' | grep -cF -- '${contains}' || true
    Should Be Equal As Integers    ${lines}    ${sessions}    ${sessions} sessions should have ${field} with ${contains} read from their kept request

Stop Redis
    [Documentation]    The shard's lock is away (ADR 0031 point 3); the
    ...    CP refuses admissions and endings until Start Redis.
    [Arguments]    ${redis}
    ${rc}    ${out} =    Run And Return Rc And Output    docker stop ${redis}
    Should Be Equal As Integers    ${rc}    0    ${out}

Start Redis
    [Arguments]    ${redis}
    ${rc}    ${out} =    Run And Return Rc And Output    docker start ${redis}
    Should Be Equal As Integers    ${rc}    0    ${out}

Wipe CP Journal
    [Documentation]    Runtime state lost, configuration kept: in
    ...    Kubernetes the journal is a PVC and the configuration a
    ...    custom resource (ADR 0019); the config/ directory stays.
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    sudo find ${CP_DATA} -mindepth 1 -maxdepth 1 ! -name config -exec rm -rf {} +
    Should Be Equal As Integers    ${rc}    0    ${out}

Vtysh On UP
    [Documentation]    The UP's own routing stack (ADR 0038 points 1 and
    ...    2): watchfrr runs the daemons in the dataplane namespace and
    ...    their vty sockets are on the filesystem, so vtysh needs no
    ...    namespace. What it shows is what the agent rendered and FRR
    ...    took, read the same way the on-demand show does (point 8).
    [Arguments]    ${up}    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    docker exec ${up} vtysh -c "${command}"
    Should Be Equal As Integers    ${rc}    0    vtysh on ${up}: ${out}
    RETURN    ${out}

UP JSON
    [Arguments]    ${up}    ${command}
    ${out} =    Vtysh On UP    ${up}    ${command} json
    ${v} =    Evaluate    json.loads($out) if $out.strip() else {}    modules=json
    RETURN    ${v}

UP RIB Route
    [Documentation]    The selected route for a prefix in the UP's
    ...    kernel RIB as zebra holds it (the instance's VRF device when
    ...    one is named), the mirror linux-cp copies into VPP (ADR 0038
    ...    point 7); an empty dict when there is none.
    [Arguments]    ${up}    ${prefix}    ${vrf}=${EMPTY}
    ${opt} =    Set Variable If    '${vrf}' == ''    ${EMPTY}    vrf ${vrf}${SPACE}
    ${show} =    Set Variable If    ':' in '${prefix}'    show ipv6 route    show ip route
    ${t} =    UP JSON    ${up}    ${show} ${opt}${prefix}
    ${route} =    Evaluate    next(({"protocol": r.get("protocol"), "installed": bool(r.get("installed")), "nexthop": (next((n for n in r.get("nexthops", []) if n.get("fib")), None) or next((n for n in r.get("nexthops", []) if not n.get("recursive")), {})).get("ip", ""), "interface": (next((n for n in r.get("nexthops", []) if n.get("fib")), None) or {}).get("interfaceName", "")} for r in $t.get($prefix, []) if r.get("selected")), {})
    RETURN    ${route}

UP RIB Should Have
    [Arguments]    ${up}    ${prefix}    ${protocol}    ${vrf}=${EMPTY}
    ${route} =    UP RIB Route    ${up}    ${prefix}    ${vrf}
    Should Be Equal    ${route.get("protocol", "")}    ${protocol}    ${up} holds ${prefix} as ${route} in "${vrf}"

UP RIB Should Not Have
    [Arguments]    ${up}    ${prefix}    ${vrf}=${EMPTY}
    ${route} =    UP RIB Route    ${up}    ${prefix}    ${vrf}
    Should Be Empty    ${route}    ${up} holds ${prefix} in "${vrf}": ${route}

UP RIB Next Hop Should Be
    [Documentation]    The selected route's next hop as zebra resolved
    ...    it (the FIB next hop of a recursive route): a link-local
    ...    address for an OSPFv3 route and what resolves over one.
    [Arguments]    ${up}    ${prefix}    ${nexthop}    ${vrf}=${EMPTY}
    ${route} =    UP RIB Route    ${up}    ${prefix}    ${vrf}
    Should Be Equal    ${route.get("nexthop", "")}    ${nexthop}    ${up} holds ${prefix} in "${vrf}" as ${route}

UP BGP Paths
    [Documentation]    The UP's own BGP table for a prefix (locally
    ...    originated paths have the peer "0.0.0.0"), reduced as the
    ...    core's are in frr.robot.
    [Arguments]    ${up}    ${prefix}    ${vrf}=${EMPTY}
    ${opt} =    Set Variable If    '${vrf}' == ''    ${EMPTY}    vrf ${vrf}${SPACE}
    ${show} =    Set Variable If    ':' in '${prefix}'    show bgp ipv6 unicast    show ip bgp
    ${t} =    UP JSON    ${up}    ${show} ${opt}${prefix}
    ${paths} =    Evaluate    [{"peer": p.get("peer", {}).get("peerId", ""), "locPrf": p.get("locPrf"), "best": bool(p.get("bestpath", {}).get("overall")), "nexthop": (p.get("nexthops") or [{}])[0].get("ip", ""), "aspath": p.get("aspath", {}).get("string", ""), "community": p.get("community", {}).get("string", ""), "largeCommunity": p.get("largeCommunity", {}).get("string", "")} for p in $t.get("paths", [])]
    RETURN    ${paths}

UP BGP Should Hold
    [Arguments]    ${up}    ${prefix}    ${vrf}=${EMPTY}
    ${paths} =    UP BGP Paths    ${up}    ${prefix}    ${vrf}
    Should Not Be Empty    ${paths}    ${up}'s BGP table has no path for ${prefix}
    RETURN    ${paths}[0]

UP BGP Should Not Hold
    [Arguments]    ${up}    ${prefix}    ${vrf}=${EMPTY}
    ${paths} =    UP BGP Paths    ${up}    ${prefix}    ${vrf}
    Should Be Empty    ${paths}    ${up}'s BGP table holds ${prefix}: ${paths}

UP FIB Should Contain
    [Documentation]    The prefix is in VPP's own table (the default one
    ...    or the VRF's), which is where forwarding happens: a route
    ...    FRR holds that linux-cp did not mirror forwards nothing.
    [Arguments]    ${up}    ${prefix}    ${vrf}=${EMPTY}
    ${family} =    Set Variable If    ':' in '${prefix}'    ip6    ip
    ${fib} =    FIB Table    ${up}    ${vrf}    ${family}
    Should Contain    ${fib}    ${prefix}    ${prefix} is not in ${up}'s VPP table "${vrf}"

UP FIB Should Not Contain
    [Arguments]    ${up}    ${prefix}    ${vrf}=${EMPTY}
    ${family} =    Set Variable If    ':' in '${prefix}'    ip6    ip
    ${fib} =    FIB Table    ${up}    ${vrf}    ${family}
    Should Not Contain    ${fib}    ${prefix}    ${prefix} leaked into ${up}'s VPP table "${vrf}"

FRR Reload Delta Should Be Empty
    [Documentation]    ADR 0038 point 6: the rendered file is the one
    ...    source of truth on the UP, so after every commit, the in-place
    ...    group flip included, frr-reload's test against the running
    ...    configuration has nothing to add or delete. frr-reload's own
    ...    log lines are not a delta; a delta has "Lines To Delete" or
    ...    "Lines To Add".
    [Arguments]    ${up}
    ${rc}    ${out} =    Docker Exec    ${up}    /usr/lib/frr/frr-reload.py --test /etc/frr/frr.conf 2>&1
    Should Be Equal As Integers    ${rc}    0    frr-reload --test failed on ${up}: ${out}
    Should Not Contain    ${out}    Lines To Delete    ${up}'s running configuration drifted from the rendered file: ${out}
    Should Not Contain    ${out}    Lines To Add    ${up}'s running configuration drifted from the rendered file: ${out}

FRR Daemon PID
    [Documentation]    The pid of one FRR daemon on the UP; a changed
    ...    pid is a restart (ADR 0038 point 10 forbids one on a
    ...    dataplane epoch).
    [Arguments]    ${up}    ${daemon}
    ${pid} =    Docker Exec Should Succeed    ${up}    pgrep -x ${daemon}
    RETURN    ${pid}

Kill FRR Daemon
    [Documentation]    SIGKILL on one daemon; watchfrr restarts it and
    ...    reloads the integrated configuration into it.
    [Arguments]    ${up}    ${daemon}
    Docker Exec Should Succeed    ${up}    pkill -9 -x ${daemon}

FRR Daemon Should Run
    [Documentation]    The daemon answers vtysh: `show daemons` lists
    ...    those that do, which is what the routing driver reads too.
    [Arguments]    ${up}    ${daemon}
    ${out} =    Docker Exec Should Succeed    ${up}    vtysh -c "show daemons"
    Should Contain    ${out.split()}    ${daemon}    ${daemon} does not run on ${up}: ${out}

FRR Daemon Should Not Run
    [Arguments]    ${up}    ${daemon}
    ${out} =    Docker Exec Should Succeed    ${up}    vtysh -c "show daemons"
    Should Not Contain    ${out.split()}    ${daemon}    ${daemon} runs on ${up}: ${out}

A Dead Daemon Was Restarted At Once
    [Documentation]    ADR 0140: watchfrr starts the restart when it sees
    ...    the daemon gone, not at its next poll, which came up to five
    ...    and a half seconds later. Both lines are watchfrr's own, on
    ...    the clock the container's log puts on them.
    [Arguments]    ${up}    ${daemon}
    ${result} =    Run Process    docker    logs    -t    ${up}    stderr=STDOUT
    ${seen} =    Evaluate    [l.split()[0] for l in $result.stdout.splitlines() if '${daemon} state -> down : read returned EOF' in l]
    Should Not Be Empty    ${seen}    watchfrr never saw ${daemon} go on ${up}
    ${restarts} =    Evaluate    [l.split()[0] for l in $result.stdout.splitlines() if 'Forked background command' in l and l.split()[0] >= $seen[-1]]
    Should Not Be Empty    ${restarts}    ${up} has not restarted ${daemon}
    ${ms} =    Evaluate    round((datetime.datetime.fromisoformat($restarts[0][:26]) - datetime.datetime.fromisoformat($seen[-1][:26])).total_seconds() * 1000)    modules=datetime
    Log    ${daemon} on ${up} was restarted ${ms} ms after it was seen dead    console=yes
    Should Be True    ${ms} < 500    ${daemon} on ${up} waited ${ms} ms for its restart

Subscriber Kernel Routes
    [Documentation]    The kernel routes of the subscriber route protocol
    ...    (230, kernelnet.SubscriberRouteProtocol) in every table of the
    ...    member's dataplane namespace, both families (ADR 0118).
    [Arguments]    ${up}
    ${rc}    ${out} =    Docker Exec    ${up}    ip -n dataplane -4 route show proto 230 table all; ip -n dataplane -6 route show proto 230 table all
    Should Be Equal As Integers    ${rc}    0    ${out}
    RETURN    ${out}

Subscriber Kernel Prefixes
    [Documentation]    The prefixes of the member's subscriber routes, a
    ...    host route written with its length, sorted.
    [Arguments]    ${up}
    ${out} =    Subscriber Kernel Routes    ${up}
    # The listing filters on the protocol, so its lines do not name it;
    # ip prints a host route without its length.
    ${prefixes} =    Evaluate    sorted(p if '/' in p else p + ('/128' if ':' in p else '/32') for p in (l.split()[1] for l in $out.splitlines() if l.startswith('blackhole ')))
    RETURN    ${prefixes}

Subscriber Kernel Routes Should Number
    [Arguments]    ${up}    ${expected}
    ${prefixes} =    Subscriber Kernel Prefixes    ${up}
    ${n} =    Get Length    ${prefixes}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} subscriber routes, want ${expected}: ${prefixes}

Dataplane Attached Longer Than
    [Documentation]    The member's agent has logged no attachment to a
    ...    VPP in the last seconds given: the one it holds is that old.
    ...    A VPP that dies before it has run its healthy life (two
    ...    minutes, vpp.HealthyLife) is a failed relaunch and its taps'
    ...    carrier is let go (ADR 0120 point 7); a case that proves a
    ...    restart is ridden out waits for this first.
    [Arguments]    ${up}    ${seconds}
    ${rc}    ${recent} =    Run And Return Rc And Output
    ...    docker logs --since ${seconds}s ${up} 2>&1 | grep -c "vpp punt attached"
    Should Be Equal As Integers    ${recent}    0    ${up} attached to its VPP less than ${seconds} s ago

IPoE Sessions TX Packets
    [Documentation]    Downstream packets bng_ipoe counted for every
    ...    session on the member (ADR 0036 point 1), summed: what the
    ...    core sent this member for its subscribers.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${m} =    Get Regexp Matches    ${out}    tx (\\d+) packets    1
    Should Not Be Empty    ${m}    no bng_ipoe session on ${up}: ${out}
    ${n} =    Evaluate    sum(int(x) for x in ${m})
    RETURN    ${n}

IPoE Sessions TX Packets Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    IPoE Sessions TX Packets    ${up}
    Should Be True    ${n} > ${previous}    the core sends ${up} no downstream yet (still ${n})

PPPoE Session TX Packets
    [Documentation]    Downstream packets the plugin encapsulated for its
    ...    session.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${n} =    Get Regexp Matches    ${out}    tx (\\d+) packets    1
    Should Not Be Empty    ${n}    no session on ${up}: ${out}
    RETURN    ${n}[0]

PPPoE Session TX Packets Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    PPPoE Session TX Packets    ${up}
    Should Be True    ${n} > ${previous}    the core sends ${up} no downstream yet (still ${n})

FreeRADIUS Ready
    [Documentation]    The server's own line once its listeners are up.
    [Arguments]    ${freeradius}    ${timeout}=60s
    Wait For Log Line    ${freeradius}    Ready to process requests    ${timeout}

Drop RADIUS Accounting
    [Documentation]    Drops every packet to FreeRADIUS's accounting port
    ...    inside its network namespace: the server stays up and answers
    ...    authentication, and a Stop sent meanwhile is lost rather than
    ...    queued in a paused process's socket.
    [Arguments]    ${freeradius}
    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${freeradius}
    ${rc}    ${out} =    Run And Return Rc And Output    sudo nsenter -t ${pid}[1] -n iptables -I INPUT -p udp --dport 1813 -j DROP
    Should Be Equal As Integers    ${rc}    0    ${out}

Restore RADIUS Accounting
    [Arguments]    ${freeradius}
    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${freeradius}
    Run And Return Rc And Output    sudo nsenter -t ${pid}[1] -n iptables -D INPUT -p udp --dport 1813 -j DROP

Radius Detail Count
    [Documentation]    Lines matching a fixed string across every
    ...    Accounting-Request the detail module wrote (one
    ...    `Attribute = value` per line, records blank-line separated),
    ...    read out of the container by tests/lib/radius-detail.sh.
    [Arguments]    ${freeradius}    ${pattern}
    ${result} =    Run Process    ${RADIUS_DETAIL_SCRIPT}    ${freeradius}    ${RADIUS_DETAIL}    count    ${pattern}
    RETURN    ${result.stdout}

Radius Detail Should Have
    [Arguments]    ${freeradius}    ${pattern}
    ${count} =    Radius Detail Count    ${freeradius}    ${pattern}
    Should Be True    ${count} > 0    no "${pattern}" in the accounting detail yet

Wait For Radius Detail
    [Arguments]    ${freeradius}    ${pattern}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    2s
    ...    Radius Detail Should Have    ${freeradius}    ${pattern}

Radius Detail Max
    [Documentation]    The largest integer value of one attribute across
    ...    the detail file: the highest cumulative the CP ever sent.
    [Arguments]    ${freeradius}    ${attr}
    ${result} =    Run Process    ${RADIUS_DETAIL_SCRIPT}    ${freeradius}    ${RADIUS_DETAIL}    max    ${attr}
    Should Be Equal As Integers    ${result.rc}    0    detail read failed: ${result.stderr}
    RETURN    ${result.stdout}

Radius Detail Last
    [Documentation]    The value of one attribute in the last record
    ...    whose Acct-Status-Type matches.
    [Arguments]    ${freeradius}    ${status}    ${attr}
    ${result} =    Run Process    ${RADIUS_DETAIL_SCRIPT}    ${freeradius}    ${RADIUS_DETAIL}    last    ${status}    ${attr}
    Should Be Equal As Integers    ${result.rc}    0    detail read failed: ${result.stderr}
    RETURN    ${result.stdout}

Radius Detail Last For
    [Documentation]    The value of one attribute in the last record of one
    ...    Acct-Session-Id whose Acct-Status-Type matches.
    [Arguments]    ${freeradius}    ${acct}    ${status}    ${attr}
    ${result} =    Run Process    ${RADIUS_DETAIL_SCRIPT}    ${freeradius}    ${RADIUS_DETAIL}    last-for    ${acct}    ${status}    ${attr}
    Should Be Equal As Integers    ${result.rc}    0    detail read failed: ${result.stderr}
    RETURN    ${result.stdout}

Radius Log Count
    [Documentation]    Lines in freeradius -X output; the server prints
    ...    every request's attributes, one per line.
    [Arguments]    ${freeradius}    ${pattern}
    ${count} =    Count Log Lines    ${freeradius}    ${pattern}
    RETURN    ${count}

SRG Condition
    [Documentation]    The member's last reported group condition as the
    ...    tree models it (OS-27; TR-459 6.9.18 as SrgStatus carries
    ...    it): the member's condition, empty before its first report.
    [Arguments]    ${cp}    ${logical_up}    ${srg}=srg-1
    ${cond} =    Member Leaf    ${cp}    ${logical_up}    condition    ${srg}
    RETURN    ${cond}

SRG Condition Should Be
    [Arguments]    ${cp}    ${logical_up}    ${expected}
    ${cond} =    SRG Condition    ${cp}    ${logical_up}
    Should Be Equal    ${cond}    ${expected}    ${logical_up} reports condition "${cond}"

Port Link
    [Documentation]    A port's link as the member last reported it
    ...    (TR-459 R-35, R-117), from the UP's ports list in the tree;
    ...    "up" or "down", empty while the port was never reported.
    [Arguments]    ${cp}    ${logical_up}    ${port}
    ${link} =    State Leaf Or Empty    ${cp}    /user-planes/user-plane[name=${logical_up}]/ports/port[name=${port}]/state/link-up
    IF    '${link}' == ''    RETURN    ${EMPTY}
    ${state} =    Set Variable If    ${link}    up    down
    RETURN    ${state}

Port Link Should Be
    [Arguments]    ${cp}    ${logical_up}    ${port}    ${expected}
    ${link} =    Port Link    ${cp}    ${logical_up}    ${port}
    Should Be Equal    ${link}    ${expected}    ${logical_up} reports ${port} "${link}"

Wait For Port Link
    [Arguments]    ${cp}    ${logical_up}    ${port}    ${expected}    ${timeout}=20s
    Wait Until Keyword Succeeds    ${timeout}    0.5s
    ...    Port Link Should Be    ${cp}    ${logical_up}    ${port}    ${expected}

Wait For SRG Condition
    [Arguments]    ${cp}    ${logical_up}    ${expected}    ${timeout}=20s
    Wait Until Keyword Succeeds    ${timeout}    0.5s
    ...    SRG Condition Should Be    ${cp}    ${logical_up}    ${expected}

PPPoE Session Holds IPv6
    [Documentation]    The one bng_pppoe session's IPv6 members as the
    ...    listing prints them (ADR 0042 amendment point 1): the SLAAC
    ...    /64 inside ${slaac} and, with ${pd}, a delegated prefix inside
    ...    ${pd}; the listing must name both.
    [Arguments]    ${up}    ${slaac}    ${pd}=${EMPTY}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    Should Match Regexp    ${out}    ${slaac}:[0-9a-f:]*/64    no SLAAC prefix inside ${slaac} on ${up}: ${out}
    IF    '${pd}' != ''
        Should Match Regexp    ${out}    ${pd}:[0-9a-f:]*/\\d+    no delegated prefix inside ${pd} on ${up}: ${out}
    END

PPPoE Session Holds No IPv6
    [Documentation]    The one bng_pppoe session is there and its listing
    ...    names no IPv6 member: no SLAAC prefix, no delegated prefix,
    ...    no link-local next hop (a link whose IPv6CP is closed).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    Should Match Regexp    ${out}    (?m)^1 session\\(s\\)    not one session on ${up}: ${out}
    Should Not Match Regexp    ${out}    (?m)^\\s+ipv6 \\S    the session on ${up} still holds IPv6: ${out}

Wait For PPPoE Session Holding IPv6
    [Arguments]    ${up}    ${slaac}    ${pd}=${EMPTY}    ${timeout}=45s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    PPPoE Session Holds IPv6    ${up}    ${slaac}    ${pd}

PPPoE Session RX6 Packets
    [Documentation]    Upstream IPv6 packets bng_pppoe decapsulated for
    ...    its session (ADR 0042 amendment point 5).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${n} =    Get Regexp Matches    ${out}    rx6 (\\d+) packets    1
    Should Not Be Empty    ${n}    no session on ${up}: ${out}
    RETURN    ${n}[0]

PPPoE Session RX6 Packets Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    PPPoE Session RX6 Packets    ${up}
    Should Be True    ${n} > ${previous}    ${up} decapsulated no IPv6 yet (still ${n})

PPPoE Session TX6 Packets
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${n} =    Get Regexp Matches    ${out}    tx6 (\\d+) packets    1
    Should Not Be Empty    ${n}    no session on ${up}: ${out}
    RETURN    ${n}[0]

PPPoE Session TX6 Packets Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    PPPoE Session TX6 Packets    ${up}
    Should Be True    ${n} > ${previous}    ${up} encapsulated no IPv6 yet (still ${n})

PPPoE RA Times In Capture
    [Documentation]    The epoch times of every Router Advertisement the
    ...    virtual MAC framed inside a PPPoE session on a bridge capture
    ...    (ADR 0041 amendment point 1): tcpdump prints the PPPoE session
    ...    and the ICMPv6 type.
    [Arguments]    ${capture}    ${vmac}
    ${times} =    Get Regexp Matches    ${capture}    (\\d+\\.\\d+) ${vmac} > [0-9a-f:]+, .*PPPoE S.*router advertisement    1
    RETURN    ${times}

PPPoE Session Id In VPP
    [Documentation]    The one bng_pppoe session's wire id, as the
    ...    listing prints it ("] id N client").
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${id} =    Get Regexp Matches    ${out}    \\] id (\\d+) client    1
    Should Not Be Empty    ${id}    no session on ${up}: ${out}
    RETURN    ${id}[0]

Session Link Local In VPP
    [Documentation]    The peer's link-local the one bng_pppoe session
    ...    holds (fe80:: plus its IPv6CP identifier, rfc5072 sec 5), as
    ...    the listing prints it.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${ll} =    Get Regexp Matches    ${out}    (fe80:[0-9a-f:]+)    1
    Should Not Be Empty    ${ll}    no link-local on ${up}'s session: ${out}
    RETURN    ${ll}[0]

PPPoE RAs Sent
    [Documentation]    RAs bng_srg sent on PPP links of the member, from
    ...    `show bng srg ra` (the per-link rows; ADR 0041 amendment point
    ...    1), summed.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng srg ra
    # A link row reads "<circuit> sess <id> <mac> Max Min Lifetime
    # Listeners RA-mcast ..."; a link's RAs count in the mcast column
    # (all-nodes inside the session).
    ${m} =    Get Regexp Matches    ${out}    sess \\d+ [0-9a-f:]+\\s+\\d+\\s+\\d+\\s+\\d+\\s+\\d+\\s+(\\d+)    1
    ${n} =    Evaluate    sum(int(x) for x in ${m})
    RETURN    ${n}

Scrape CP Metrics
    [Documentation]    One scrape of the CP's /metrics (ADR 0044 point 9)
    ...    from inside its network namespace: the exposition text.
    [Arguments]    ${cp}
    ${rc}    ${out} =    Run And Return Rc And Output    ${CURDIR}/lib/scrape-cp.sh ${cp}
    Should Be Equal As Integers    ${rc}    0    scrape refused: ${out}
    RETURN    ${out}

CP Metrics Should Pass Promtool
    [Documentation]    `promtool check metrics` over one scrape, the
    ...    format oracle (research/operational-state.md, the oracles).
    [Arguments]    ${cp}
    ${rc}    ${out} =    Run And Return Rc And Output    ${CURDIR}/lib/scrape-cp.sh ${cp} check
    Should Be Equal As Integers    ${rc}    0    promtool check metrics: ${out}

Metric Sum
    [Documentation]    The sum of every sample of the family whose
    ...    labels contain each of the name="value" pairs given; 0 when
    ...    none match.
    [Arguments]    ${body}    ${name}    @{pairs}
    # A lambda, because Robot's variables are not visible inside a
    # generator's own scope at the top of an Evaluate.
    ${n} =    Evaluate    (lambda b, n, ps: sum(float(l.rsplit(' ', 1)[1]) for l in b.splitlines() if l.split('{')[0].split(' ')[0] == n and all(p in l for p in ps)))($body, $name, $pairs)
    RETURN    ${n}

Run CLI
    [Documentation]    The product's CLI in the CP container over the
    ...    loopback dev listener (ADR 0044 point 10, OS-37); fails when
    ...    it exits non-zero; returns what it printed.
    [Arguments]    ${cp}    @{args}
    ${result} =    Run Process    docker    exec    ${cp}    /usr/bin/osvbng    @{args}
    Should Be Equal As Integers    ${result.rc}    0    osvbng ${args} failed: ${result.stdout} ${result.stderr}
    RETURN    ${result.stdout}

CLI Table
    [Documentation]    `osvbng show <view|path>` read back as one dict per
    ...    row keyed by the header; the CLI pads columns with at least
    ...    two spaces, so a run of two or more splits cells. A view of
    ...    several tables prints each under a line that names it, a
    ...    blank line between them (user-planes since ADR 0127, pools):
    ...    the rows are the first table's, read past its name. A name is
    ...    told from a header by being one cell with a line under it, so
    ...    this does not read a table of one column.
    [Arguments]    ${cp}    ${what}
    ${out} =    Run CLI    ${cp}    show    ${what}
    ${first} =    Evaluate    list(itertools.takewhile(lambda l: l.strip(), $out.strip().splitlines()))    modules=itertools
    ${named} =    Evaluate    len($first) > 1 and len(re.split(r' {2,}', $first[0].strip())) == 1    modules=re
    ${table} =    Evaluate    $first[1:] if $named else $first
    ${rows} =    Evaluate    [dict(zip(re.split(r' {2,}', $table[0].strip()), re.split(r' {2,}', l.strip()))) for l in $table[1:]]    modules=re
    RETURN    ${rows}

CLI Members Should Match The Tree
    [Documentation]    The srg view's rows for srg-1 carry each member's
    ...    requested and operational state as the tree reads them over
    ...    gnmic, the active member first named.
    [Arguments]    ${cp}    ${active}    ${backup}
    ${rows} =    CLI Table    ${cp}    srg
    ${mine} =    Evaluate    {r['user-plane']: r for r in $rows if r['resilience-group'] == 'srg-1'}
    Length Should Be    ${mine}    2    the srg view's members of srg-1: ${rows}
    FOR    ${member}    ${want}    IN    ${active}    ACTIVE    ${backup}    BACKUP
        ${state} =    Member State    ${cp}    ${member}
        Should Be Equal    ${mine}[${member}][operational-state]    ${state}[operational-state]
        Should Be Equal    ${mine}[${member}][requested-state]    ${state}[requested-state]
        Should Be Equal    ${mine}[${member}][operational-state]    ${want}
    END

CLI Action
    [Documentation]    One action verb of the CLI (clear subscriber,
    ...    clear circuit, announce); its output tree read back as a dict
    ...    of the top-level `name: value` lines.
    [Arguments]    ${cp}    @{words}
    ${out} =    Run CLI    ${cp}    @{words}    -m    lab
    ${output} =    Evaluate    dict(l.split(': ', 1) for l in $out.splitlines() if ': ' in l)
    RETURN    ${output}

Radclient
    [Documentation]    One request from radclient in the FreeRADIUS
    ...    container (the oracle: the Request Authenticator over zeroed
    ...    octets, the reply's authenticators verified), the attributes
    ...    one per line; returns everything it printed. The suite names
    ...    ${freeradius}, the DAS as ${das} and its secret ${coa-secret};
    ...    to sends elsewhere (a replica that should not answer).
    [Arguments]    ${code}    ${attrs}    ${secret}=${coa-secret}    ${tries}=2    ${to}=${das}
    ${result} =    Run Process    docker    exec    -i    ${freeradius}    radclient    -x    -t    1    -r    ${tries}
    ...    ${to}    ${code}    ${secret}    stdin=${attrs}\n    stderr=STDOUT    timeout=20s
    Log    ${result.stdout}
    RETURN    ${result.stdout}

Session Table
    [Documentation]    Every session's id, Acct-Session-Id, accounting
    ...    username and address, from the subscribers tree.
    [Arguments]    ${cp}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${rows} =    Create List
    FOR    ${id}    IN    @{ids}
        ${state} =    Subscriber State    ${cp}    ${id}
        # A subscriber refused after its RADIUS accept (a NAT pool with no
        # address left, tests/41) is in the tree without an accounting
        # block for a moment, retrying: not a row.
        ${acct} =    Evaluate    next((v for k, v in $state.items() if k == 'accounting' or k.endswith(':accounting')), None)
        IF    $acct is None or 'session-id' not in $acct    CONTINUE
        ${ip} =    Evaluate    next(v for k, v in $state.items() if k.endswith('ipv4-address'))
        ${row} =    Create Dictionary    id=${id}    acct=${acct}[session-id]    user=${acct}[username]    ip=${ip}
        Append To List    ${rows}    ${row}
    END
    RETURN    ${rows}

IPoE Session Clamp Should Be
    [Documentation]    The MSS clamp bng_ipoe holds for the session at the
    ...    address: the circuit line under its client line.
    [Arguments]    ${up}    ${ip}    ${v4}    ${v6}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${pattern} =    Replace String    ${ip}    .    \\.
    # A dual-stack session prints its IPv6 address and prefix between
    # the IPv4 address and the table (ADR 0042 point 1).
    ${m} =    Get Regexp Matches    ${out}    ${pattern} [^\\n]*?vrf[^\\n]*\\n\\s+circuit [^\\n]*? mss (\\d+) (\\d+)    1    2
    Should Not Be Empty    ${m}    no bng_ipoe session at ${ip} on ${up}: ${out}
    Should Be Equal    ${m}[0][0] ${m}[0][1]    ${v4} ${v6}    the clamp of ${ip} on ${up}

Session Local MACs In VPP
    [Documentation]    The local MAC every IPoE and PPPoE session on a
    ...    member carries, the source of its downstream frames: the
    ...    group's virtual MAC on a grouped port (TR-459 4.4.6), the
    ...    port's own on an ungrouped one.
    [Arguments]    ${up}
    ${ipoe} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${pppoe} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${a} =    Get Regexp Matches    ${ipoe}    client \\S+ (\\d+\\.\\d+\\.\\d+\\.\\d+)[^\\n]* local (\\S+)    1    2
    ${b} =    Get Regexp Matches    ${pppoe}    local (\\S+) (\\d+\\.\\d+\\.\\d+\\.\\d+)    2    1
    ${all} =    Combine Lists    ${a}    ${b}
    ${macs} =    Evaluate    {ip: mac for ip, mac in $all}
    RETURN    ${macs}

Radius Records
    [Documentation]    Every Accounting-Request in the detail file, in
    ...    the order the server wrote them, each a dictionary (status,
    ...    id, user, class, cause, time, session_time, in_packets,
    ...    out_packets, in_octets, out_octets; tests/lib/radius-detail.sh
    ...    records).
    [Arguments]    ${freeradius}
    ${result} =    Run Process    ${RADIUS_DETAIL_SCRIPT}    ${freeradius}    ${RADIUS_DETAIL}    records
    Should Be Equal As Integers    ${result.rc}    0    detail read failed: ${result.stderr}
    ${records} =    Evaluate    [json.loads(l) for l in $result.stdout.splitlines() if l.strip()]    modules=json
    RETURN    ${records}

Radius Event Count
    [Documentation]    The accounting events of one Acct-Status-Type in
    ...    the detail file, each counted once. A retransmission that
    ...    changed Acct-Delay-Time is a new request with a new Identifier
    ...    (rfc2866 5.2, rfc5080 2.2.1), so a server that answered the
    ...    first too slowly logs a second record (#299: tests/20's
    ...    Accounting-On at load 8); both carry the event's
    ...    Acct-Session-Id and Event-Timestamp, the instant of the event
    ...    (rfc2869 5.3), which identify it.
    [Arguments]    ${freeradius}    ${status}
    ${records} =    Radius Records    ${freeradius}
    ${n} =    Evaluate    len({(r['id'], r['event']) for r in $records if r['status'] == $status})
    RETURN    ${n}

Radius Event Count Should Be
    [Arguments]    ${freeradius}    ${status}    ${expected}
    ${n} =    Radius Event Count    ${freeradius}    ${status}
    Should Be Equal As Integers    ${n}    ${expected}    ${n} ${status} events, want ${expected}

Every Start Should Have Its Stop
    [Documentation]    Every Acct-Session-Id with a Start has one Stop
    ...    event and none has a Stop without a Start (rfc2866 5.1).
    [Arguments]    ${freeradius}
    ${records} =    Radius Records    ${freeradius}
    ${starts} =    Evaluate    sorted({r['id'] for r in $records if r['status'] == 'Start'})
    ${stops} =    Evaluate    sorted({r['id'] for r in $records if r['status'] == 'Stop'})
    ${twice} =    Evaluate    sorted({i for i in $stops if len({r['event'] for r in $records if r['id'] == i and r['status'] == 'Stop'}) > 1})
    Lists Should Be Equal    ${starts}    ${stops}    sessions started and stopped differ
    Should Be Empty    ${twice}    sessions with more than one Stop: ${twice}

Accounting Should Hold
    [Documentation]    The accounting invariants of a restart (RSV-16,
    ...    RSV-18; rfc2866 5.1 and 5.5, rfc2869 2.1): the Accounting-On
    ...    count is the one at the fresh journal, each session named has
    ...    exactly one Start under its Acct-Session-Id, and every
    ...    session's packets and octets in both directions never go
    ...    down from one record to the next, the Stop included. Events
    ...    are counted, not records (Radius Event Count).
    [Arguments]    ${freeradius}    ${accounting-on}    @{sessions}
    ${records} =    Radius Records    ${freeradius}
    ${ons} =    Evaluate    len({r['event'] for r in $records if r['status'] == 'Accounting-On'})
    Should Be Equal As Integers    ${ons}    ${accounting-on}    an Accounting-On told the server every session of the NAS had ended
    FOR    ${id}    IN    @{sessions}
        ${starts} =    Evaluate    len({r['event'] for r in $records if r['id'] == '${id}' and r['status'] == 'Start'})
        Should Be Equal As Integers    ${starts}    1    ${id} has ${starts} Starts
    END
    ${regress} =    Evaluate    [(a['id'], k, a[k], b[k]) for i, b in enumerate($records) for a in [next((p for p in reversed($records[:i]) if p['id'] == b['id']), None)] if a is not None for k in ('in_packets', 'out_packets', 'in_octets', 'out_octets') if b[k] < a[k]]
    Should Be Empty    ${regress}    a counter went backwards (session, counter, before, after): ${regress}

Stop Member
    [Documentation]    The member dies where it stands, the dataplane,
    ...    the agent and the routing stack together: every process of
    ...    the container is stopped (SIGSTOP from the host, which no
    ...    process can refuse; the cgroup freezer cannot freeze VPP's
    ...    polling threads). It forwards, answers and advertises
    ...    nothing, its heartbeats stop and its adjacencies time out,
    ...    and its disk keeps the mirror, as a powered-off node's does.
    [Arguments]    ${up}
    # A process may exit between the listing and the signal (a vppctl
    # the suite ran); what matters is that the long-lived ones stop.
    Run And Return Rc And Output    for p in $(docker top ${up} -eo pid | tail -n +2); do sudo kill -STOP $p 2>/dev/null; done
    ${rc}    ${states} =    Run And Return Rc And Output    docker top ${up} -eo stat,comm | awk '$2 == "osvbng-up" || $2 == "vpp_main" || $2 == "bgpd" {print $1}'
    Should Not Match Regexp    ${states}    (?m)^[^T]    a process of ${up} is still running: ${states}

Boot Stopped Member
    [Documentation]    The stopped member boots with its disk: VPP and
    ...    the agent are killed while stopped (a new dataplane life, the
    ...    mirror kept, so the same UP state epoch), the rest continues
    ...    and the entrypoint's loop starts the agent, which launches VPP
    ...    and restores from the mirror. The routing daemons resume
    ...    rather than restart; their sessions re-form either way.
    [Arguments]    ${up}
    ${rc}    ${out} =    Run And Return Rc And Output    sudo kill -KILL $(docker top ${up} -eo pid,comm | awk '$2 == "osvbng-up" || $2 == "vpp_main" || $2 == "vpp" {print $1}')
    Should Be Equal As Integers    ${rc}    0    ${out}
    Run And Return Rc And Output    for p in $(docker top ${up} -eo pid | tail -n +2); do sudo kill -CONT $p 2>/dev/null; done

Wipe UP State
    [Documentation]    The member returns with no state (TR-459 R-124,
    ...    ADR 0026 point 1: a replaced node, a wiped mirror): VPP and
    ...    the agent are killed and the mirror removed before the
    ...    entrypoint's loop starts the agent again, so it comes up
    ...    with a new UP state epoch and an empty dataplane.
    [Arguments]    ${up}
    Docker Exec Should Succeed    ${up}    pkill -9 -x osvbng-up; pkill -9 -x vpp_main; pkill -9 -x vpp; rm -rf /var/lib/osvbng-up/*; true

CLI Result
    [Documentation]    The product's CLI in the CP container with the
    ...    arguments as given (the listener's address and credentials
    ...    among them), as a process result, so a suite asserts a
    ...    refusal's exit code and message (tests/26-gnmi-tls,
    ...    tests/27-cli-config).
    [Arguments]    ${cp}    @{args}
    ${result} =    Run Process    docker    exec    ${cp}    /usr/bin/osvbng    @{args}
    Log    ${result.stdout}\n${result.stderr}
    RETURN    ${result}

CLI Should Answer
    [Arguments]    ${cp}    @{args}
    ${result} =    CLI Result    ${cp}    @{args}
    Should Be Equal As Integers    ${result.rc}    0    osvbng ${args} failed: ${result.stdout} ${result.stderr}
    RETURN    ${result.stdout}

CLI Should Be Refused
    [Arguments]    ${cp}    ${reason}    @{args}
    ${result} =    CLI Result    ${cp}    @{args}
    Should Be Equal As Integers    ${result.rc}    1    osvbng ${args} exited ${result.rc}: ${result.stdout} ${result.stderr}
    Should Contain    ${result.stderr}    ${reason}    osvbng ${args} refused for another reason: ${result.stderr}

UP LDP Neighbor State
    [Documentation]    The state of one LDP session on the member
    ...    (rfc5036 2.5.4; ADR 0057 point 6) from ldpd's "show mpls ldp
    ...    neighbor", "none" while there is no adjacency.
    [Arguments]    ${up}    ${neighbor}
    ${s} =    UP JSON    ${up}    show mpls ldp neighbor
    ${state} =    Evaluate    next((e.get("state", "none") for e in $s.get("neighbors", []) if e.get("neighborId") == "${neighbor}"), "none")
    RETURN    ${state}

UP LDP Neighbor Should Be Operational
    [Arguments]    ${up}    ${neighbor}
    ${state} =    UP LDP Neighbor State    ${up}    ${neighbor}
    Should Be Equal    ${state}    OPERATIONAL    ${up}'s LDP session with ${neighbor} is ${state}

Wait For UP LDP Neighbor Operational
    [Arguments]    ${up}    ${neighbor}    ${timeout}=90s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    UP LDP Neighbor Should Be Operational    ${up}    ${neighbor}

Dataplane Sysctl
    [Documentation]    One sysctl as the member's dataplane namespace
    ...    holds it: the kernel's label table the driver sizes and the
    ...    per-tap input linux-cp's MPLS sync writes (ADR 0057 points 4
    ...    and 5, research/specs/linux/mpls-sysctl.md).
    [Arguments]    ${up}    ${key}
    ${out} =    Docker Exec Should Succeed    ${up}    ip netns exec dataplane sysctl -n ${key}
    RETURN    ${out.strip()}

MPLS FIB
    [Documentation]    VPP's MPLS table: the transport labels LDP
    ...    installed and the VPN labels the mirror turned into the demux
    ...    into the VRF's tables, the payload's family read from its
    ...    version nibble (ADR 0057 point 2 and its amendment for #403).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show mpls fib
    RETURN    ${out}

VPP Node Counter
    [Documentation]    One counter of one graph node from "show node
    ...    counters", 0 when the node never counted it (VPP prints only
    ...    nonzero counters).
    [Arguments]    ${up}    ${node}    ${reason}
    ${out} =    Execute VPP Command    ${up}    show node counters
    # Count, node, reason, severity (error, warn or info).
    ${hits} =    Get Regexp Matches    ${out}    (?m)^\\s*(\\d+)\\s+${node}\\s+${reason}\\s+\\S+\\s*$    1
    ${n} =    Evaluate    sum(int(h) for h in $hits)
    RETURN    ${n}

VPP Node Runtime
    [Documentation]    One node's row of "show runtime" summed over the
    ...    threads: calls, vectors and the average clocks per vector
    ...    (the Clocks column, VPP's clocks per packet), the measurement
    ...    rule 4 asks for; vectors 0 when the node never ran.
    [Arguments]    ${up}    ${node}
    ${out} =    Execute VPP Command    ${up}    show runtime
    # VPP prints the first 30 characters of a node's name in the row.
    ${name} =    Get Substring    ${node}    0    30
    ${rows} =    Get Regexp Matches    ${out}    (?m)^${name}\\s+\\S+\\s+(\\d+)\\s+(\\d+)\\s+\\d+\\s+([0-9.e+]+)\\s+[0-9.e+]+\\s*$    1    2    3
    ${calls} =    Evaluate    sum(int(r[0]) for r in $rows)
    ${vectors} =    Evaluate    sum(int(r[1]) for r in $rows)
    ${clocks} =    Evaluate    (sum(float(r[2]) * int(r[1]) for r in $rows) / $vectors) if $vectors else 0.0
    RETURN    ${calls}    ${vectors}    ${clocks}

IPoE Session Show Block
    [Documentation]    The lines `show bng_ipoe sessions` prints for the
    ...    session at the address: its `[n] client` line and the indented
    ...    lines under it, cut before the next session's, so a match on
    ...    the block never reads the next session's policer or owner as
    ...    this one's.
    [Arguments]    ${up}    ${ip}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${blocks} =    Evaluate    re.split(r'(?m)^(?=\\[\\d+\\] client )', $out)    modules=re
    ${mine} =    Evaluate    [b for b in $blocks if b.startswith('[') and ' ' + $ip + ' ' in b.splitlines()[0]]
    Length Should Be    ${mine}    1    session ${ip} on ${up}: ${out}
    RETURN    ${mine}[0]

IPoE Session Policer In VPP
    [Documentation]    The policer bng_ipoe holds for the session at the
    ...    address in one direction (up or down), as its show prints it
    ...    (ADR 0060): the pool index (node-local, read only to prove a
    ...    rewrite kept the object), the type, the cir in kbps, and the
    ...    three colors' packet counts, in a dictionary; fails when the
    ...    session has no policer that way.
    [Arguments]    ${up}    ${ip}    ${direction}
    ${block} =    IPoE Session Show Block    ${up}    ${ip}
    ${m} =    Get Regexp Matches    ${block}    \\s${direction} policer \\[(\\d+)\\] (\\S+) cir (\\d+) kbps[^\\n]*: conform (\\d+)/\\d+ exceed (\\d+)/\\d+ violate (\\d+)/\\d+    1    2    3    4    5    6
    Should Not Be Empty    ${m}    no ${direction} policer for ${ip} on ${up}: ${block}
    ${p} =    Create Dictionary    index=${m}[0][0]    type=${m}[0][1]    cir=${m}[0][2]    conform=${m}[0][3]    exceed=${m}[0][4]    violate=${m}[0][5]
    RETURN    ${p}

IPoE Session Should Have No Policer
    [Documentation]    Neither direction of the session at the address
    ...    is policed on the member.
    [Arguments]    ${up}    ${ip}
    ${block} =    IPoE Session Show Block    ${up}    ${ip}
    Should Not Contain    ${block}    policer    ${ip} on ${up} carries a policer: ${block}

IPoE Session Policer Should Be
    [Documentation]    The direction's policer type and cir in kbps on
    ...    the member, the counters whatever they are.
    [Arguments]    ${up}    ${ip}    ${direction}    ${type}    ${cir}
    ${p} =    IPoE Session Policer In VPP    ${up}    ${ip}    ${direction}
    Should Be Equal    ${p}[type] ${p}[cir]    ${type} ${cir}    the ${direction} policer of ${ip} on ${up}

IPoE Session Owner In VPP
    [Documentation]    The thread bng_ipoe chose as the session's policer
    ...    owner (ADR 0060 point 3), a node-local number shown for the
    ...    lab, never identity.
    [Arguments]    ${up}    ${ip}
    ${block} =    IPoE Session Show Block    ${up}    ${ip}
    ${m} =    Get Regexp Matches    ${block}    \\sowner thread (\\d+)    1
    Should Not Be Empty    ${m}    no owner line for ${ip} on ${up}: ${block}
    RETURN    ${m}[0]

Scheduler In Show Block
    [Documentation]    The downstream scheduler of one session's show
    ...    block, as bng_ipoe and bng_pppoe print bng_qos's line (ADR
    ...    0060 point 4): the pool index (node-local, read only to prove
    ...    a rewrite kept the object), the class mode, the rate in kbps,
    ...    and each class's enqueued, dequeued, overflow and CoDel packet
    ...    counts in a dictionary keyed by the class; fails when the
    ...    block carries no scheduler.
    [Arguments]    ${block}    ${what}
    ${m} =    Get Regexp Matches    ${block}    \\sdown scheduler \\[(\\d+)\\] (\\S+) rate (\\d+) kbps    1    2    3
    Should Not Be Empty    ${m}    no scheduler for ${what}: ${block}
    ${classes} =    Evaluate    {c: dict(queued=int(q), enqueued=int(e), dequeued=int(d), overflow=int(o), codel=int(k)) for c, q, e, d, o, k in re.findall(r'\\s(voice|video|best-effort|bulk): queued (\\d+), enqueued (\\d+)/\\d+ dequeued (\\d+)/\\d+ overflow (\\d+)/\\d+ codel (\\d+)/\\d+', $block)}    modules=re
    ${s} =    Create Dictionary    index=${m}[0][0]    mode=${m}[0][1]    rate=${m}[0][2]    classes=${classes}
    RETURN    ${s}

IPoE Session Scheduler In VPP
    [Arguments]    ${up}    ${ip}
    ${block} =    IPoE Session Show Block    ${up}    ${ip}
    ${s} =    Scheduler In Show Block    ${block}    ${ip} on ${up}
    RETURN    ${s}

IPoE Session Should Have No Scheduler
    [Documentation]    The session at the address is unshaped on the
    ...    member.
    [Arguments]    ${up}    ${ip}
    ${block} =    IPoE Session Show Block    ${up}    ${ip}
    Should Not Contain    ${block}    scheduler    ${ip} on ${up} carries a scheduler: ${block}

IPoE Session Scheduler Should Be
    [Documentation]    The scheduler's class mode and rate in kbps on
    ...    the member, the counters whatever they are.
    [Arguments]    ${up}    ${ip}    ${mode}    ${rate}
    ${s} =    IPoE Session Scheduler In VPP    ${up}    ${ip}
    Should Be Equal    ${s}[mode] ${s}[rate]    ${mode} ${rate}    the scheduler of ${ip} on ${up}

PPPoE Session Show Block
    [Documentation]    The lines `show bng_pppoe sessions` prints for the
    ...    session at the IPv4 address: its `[n] id N client` line and
    ...    the indented lines under it, cut before the next session's
    ...    (IPoE Session Show Block's reason).
    [Arguments]    ${up}    ${ip}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${blocks} =    Evaluate    re.split(r'(?m)^(?=\\[\\d+\\] id \\d+ client )', $out)    modules=re
    ${mine} =    Evaluate    [b for b in $blocks if b.startswith('[') and ' ' + $ip + ' ' in b.splitlines()[0]]
    Length Should Be    ${mine}    1    session ${ip} on ${up}: ${out}
    RETURN    ${mine}[0]

PPPoE Session Policer In VPP
    [Documentation]    IPoE Session Policer In VPP for a PPPoE session,
    ...    by its IPv4 address.
    [Arguments]    ${up}    ${ip}    ${direction}
    ${block} =    PPPoE Session Show Block    ${up}    ${ip}
    ${m} =    Get Regexp Matches    ${block}    \\s${direction} policer \\[(\\d+)\\] (\\S+) cir (\\d+) kbps[^\\n]*: conform (\\d+)/\\d+ exceed (\\d+)/\\d+ violate (\\d+)/\\d+    1    2    3    4    5    6
    Should Not Be Empty    ${m}    no ${direction} policer for ${ip} on ${up}: ${block}
    ${p} =    Create Dictionary    index=${m}[0][0]    type=${m}[0][1]    cir=${m}[0][2]    conform=${m}[0][3]    exceed=${m}[0][4]    violate=${m}[0][5]
    RETURN    ${p}

PPPoE Session Scheduler In VPP
    [Arguments]    ${up}    ${ip}
    ${block} =    PPPoE Session Show Block    ${up}    ${ip}
    ${s} =    Scheduler In Show Block    ${block}    ${ip} on ${up}
    RETURN    ${s}

PPPoE Session Owner In VPP
    [Arguments]    ${up}    ${ip}
    ${block} =    PPPoE Session Show Block    ${up}    ${ip}
    ${m} =    Get Regexp Matches    ${block}    \\sowner thread (\\d+)    1
    Should Not Be Empty    ${m}    no owner line for ${ip} on ${up}: ${block}
    RETURN    ${m}[0]

Port Trees In VPP
    [Documentation]    The port trees `show bng_qos ports` prints on the
    ...    member (ADR 0060 point 5), a list of dictionaries: the port's
    ...    interface name, rate in kbps, owner thread (node-local, read
    ...    to prove the owner exists, never compared across members),
    ...    the schedulers attached, whether the port is active, and the
    ...    groups as dictionaries of svids, rate, weight, attached and
    ...    active.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_qos ports
    ${trees} =    Evaluate    [dict(port=m[1], rate=int(m[2]), owner=int(m[3]), attached=int(m[4]), active=bool(m[5]), groups=[dict(svids=g[0], rate=(int(g[1]) if g[1] else 0), weight=int(g[2]), attached=int(g[3]), active=bool(g[4])) for g in re.findall(r'\\n {4}group \\d+: svids ([^,]+), (?:rate (\\d+) kbps[^,]*, tokens -?\\d+|no rate), weight (\\d+)[^,]*, deficit -?\\d+, (\\d+) attached(, active)?', m[0])]) for m in re.findall(r'(?s)(^\\[\\d+\\] (\\S+) rate (\\d+) kbps[^\\n]*owner thread (\\d+)[^\\n]*?(\\d+) scheduler\\(s\\) attached(, active)?.*?)(?=^\\[|\\Z)', $out, re.M)]    modules=re
    RETURN    ${trees}

CGNAT Pools In VPP
    [Documentation]    The pools cgnat holds on the member, from `show
    ...    cgnat pools` (ADR 0062; design/cgnat.md "cgnat"), a dictionary
    ...    per pool in the plugin's own vocabulary: id (the tree's id, the
    ...    IPFIX natInstanceID), outside-table, port-start, port-end,
    ...    block-size, blocks-per-address, filtering, inside-tables and
    ...    prefixes (lists), max-sessions-per-subscriber, max-blocks,
    ...    rate-limit, capacity (max-sessions), the four timeouts and
    ...    port-rest, then the counters summed over the workers:
    ...    mappings, sessions, created, expired, in2out, out2in, the
    ...    drops by name with a -drops suffix (port-exhaustion,
    ...    session-limit, rate-limit, capacity, no-mapping, filtered,
    ...    portless), handoffs, congestion-drops, icmp-errors (sent to
    ...    subscribers), events, barriers, the plugin's one-shot barrier
    ...    count (the same number on every pool: it is the plugin's, not
    ...    the pool's), then the 1.1 paths: icmp-errors-translated,
    ...    icmp-no-mapping-drops, icmp-unsupported-drops, hairpinned,
    ...    fragments, and the 1.2 ones: destinations (the no-translate
    ...    set as programmed, a list, "none" when empty) and bypassed.
    ...    Table ids are node-local and read only to show the pool is
    ...    programmed, never compared across members (rule 5).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show cgnat pools
    ${keys} =    Create List    id    outside-table    port-start    port-end    block-size    blocks-per-address    filtering
    ...    inside-tables    prefixes    destinations    max-sessions-per-subscriber    max-blocks    rate-limit    capacity
    ...    timeout-udp    timeout-tcp-established    timeout-tcp-transitory    timeout-icmp    port-rest
    ...    mappings    sessions    created    expired    in2out    out2in
    ...    port-exhaustion-drops    session-limit-drops    rate-limit-drops    capacity-drops    no-mapping-drops    filtered-drops    portless-drops
    ...    handoffs    congestion-drops    icmp-errors    events    barriers
    ...    icmp-errors-translated    icmp-no-mapping-drops    icmp-unsupported-drops    hairpinned    fragments    bypassed
    ${pools} =    Evaluate    [dict(zip($keys, [(v.split() if k in ('inside-tables', 'prefixes', 'destinations') else v if k == 'filtering' else int(v)) for k, v in zip($keys, m)])) for m in re.findall(r'pool (\\d+): outside table (\\d+), ports (\\d+)-(\\d+) in blocks of (\\d+) \\((\\d+) per address\\), (\\S+) filtering\\n {2}inside tables:([^\\n]*)\\n {2}outside prefixes:([^\\n]*)\\n {2}no-translate destinations:([^\\n]*)\\n {2}limits: (\\d+) sessions per subscriber, (\\d+) blocks, rate (\\d+)/s, capacity (\\d+); timeouts udp (\\d+) tcp (\\d+)/(\\d+) icmp (\\d+), port rest (\\d+)\\n {2}mappings (\\d+) sessions (\\d+) created (\\d+) expired (\\d+) in2out (\\d+) out2in (\\d+)\\n {2}drops: port exhaustion (\\d+) session limit (\\d+) rate (\\d+) capacity (\\d+) no mapping (\\d+) filtered (\\d+) portless (\\d+)\\n {2}handoffs (\\d+) congestion drops (\\d+) icmp errors sent (\\d+) events (\\d+); barriers taken by cgnat (\\d+)\\n {2}icmp errors translated (\\d+), dropped: no mapping (\\d+) unsupported (\\d+); hairpinned (\\d+) fragments (\\d+) bypassed (\\d+)', $out)]    modules=re
    RETURN    ${pools}

CGNAT Pool In VPP
    [Documentation]    One pool of the show by its id; fails when the
    ...    member does not hold it.
    [Arguments]    ${up}    ${pool_id}
    ${pools} =    CGNAT Pools In VPP    ${up}
    ${mine} =    Evaluate    [p for p in $pools if p['id'] == int($pool_id)]
    Length Should Be    ${mine}    1    pool ${pool_id} on ${up}: ${pools}
    RETURN    ${mine}[0]

CGNAT Pool Field
    [Documentation]    One named field of one pool's show on the member
    ...    (CGNAT Pools In VPP's keys).
    [Arguments]    ${up}    ${pool_id}    ${field}
    ${p} =    CGNAT Pool In VPP    ${up}    ${pool_id}
    RETURN    ${p}[${field}]

CGNAT Pool Field Should Be
    [Arguments]    ${up}    ${pool_id}    ${field}    ${expected}
    ${v} =    CGNAT Pool Field    ${up}    ${pool_id}    ${field}
    Should Be Equal As Strings    ${v}    ${expected}    pool ${pool_id} on ${up} reads ${field} ${v}, want ${expected}

CGNAT Pool Field Exceeds
    [Arguments]    ${up}    ${pool_id}    ${field}    ${previous}
    ${v} =    CGNAT Pool Field    ${up}    ${pool_id}    ${field}
    Should Be True    ${v} > ${previous}    pool ${pool_id} on ${up}: ${field} did not move (still ${v})

CGNAT Barriers
    [Documentation]    The worker barriers cgnat has taken on the member
    ...    since its dataplane started (ADR 0062 point 5: a pool change
    ...    takes one, a mapping never does), from the pools show's
    ...    trailer, which is printed with or without pools.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show cgnat pools
    ${m} =    Get Regexp Matches    ${out}    barriers taken by cgnat (\\d+)    1
    Should Not Be Empty    ${m}    cgnat did not answer on ${up}: ${out}
    RETURN    ${m}[-1]

CGNAT Mappings In VPP
    [Documentation]    The mappings cgnat holds on the member, from `show
    ...    cgnat mappings`, a dictionary each: table (node-local), inside
    ...    (the subscriber's address, the identity), pool (the tree's
    ...    id), owner (the thread the member chose, its own, never
    ...    compared across members), withdrawing, sessions, ports-in-use
    ...    (held by a session), ports-resting (in the rest ring and held
    ...    by none, rfc6888 REQ-8), blocks (a list of dictionaries: outside,
    ...    port-start, port-end, in host order), in2out and out2in
    ...    packets and bytes, and the three drop counters.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show cgnat mappings
    ${mappings} =    Evaluate    [dict(table=int(m[0]), inside=m[1], pool=int(m[2]), owner=int(m[3]), withdrawing=bool(m[4]), sessions=int(m[5]), *\*{'ports-in-use': int(m[6]), 'ports-resting': int(m[7])}, blocks=[dict(outside=b[0], *\*{'port-start': int(b[1]), 'port-end': int(b[2])}) for b in re.findall(r'(\\d+\\.\\d+\\.\\d+\\.\\d+):(\\d+)-(\\d+)', m[8])], in2out=int(m[9]), *\*{'in2out-bytes': int(m[10])}, out2in=int(m[11]), *\*{'out2in-bytes': int(m[12]), 'exhausted-drops': int(m[13]), 'limit-drops': int(m[14]), 'rate-drops': int(m[15]), 'portless-drops': int(m[16])}) for m in re.findall(r'table (\\d+) (\\d+\\.\\d+\\.\\d+\\.\\d+) pool (\\d+) owner thread (\\d+)( \\(withdrawing\\))?: (\\d+) sessions, (\\d+) ports in use, (\\d+) resting,((?: \\d+\\.\\d+\\.\\d+\\.\\d+:\\d+-\\d+)*)\\n {4}in2out (\\d+) pkts (\\d+) bytes, out2in (\\d+) pkts (\\d+) bytes, drops: exhausted (\\d+) limit (\\d+) rate (\\d+) portless (\\d+)', $out)]    modules=re
    RETURN    ${mappings}

CGNAT Mappings In VPP Should Be
    [Documentation]    The member holds exactly that many mappings, the
    ...    ones being withdrawn not counted.
    [Arguments]    ${up}    ${expected}
    ${mappings} =    CGNAT Mappings In VPP    ${up}
    ${live} =    Evaluate    [m for m in $mappings if not m['withdrawing']]
    Length Should Be    ${live}    ${expected}    ${up} holds ${live}

Wait For CGNAT Mappings In VPP
    [Arguments]    ${up}    ${expected}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    CGNAT Mappings In VPP Should Be    ${up}    ${expected}

CGNAT Mappings For
    [Documentation]    The mappings of one inside address on the member,
    ...    withdrawing ones included: one for a translated subscriber,
    ...    none for an untranslated one or after its release, never two
    ...    (the flap case).
    [Arguments]    ${up}    ${inside}
    ${mappings} =    CGNAT Mappings In VPP    ${up}
    ${mine} =    Evaluate    [m for m in $mappings if m['inside'] == $inside]
    RETURN    ${mine}

CGNAT Mapping For
    [Documentation]    The one mapping of the inside address on the
    ...    member; fails when there is none or more than one.
    [Arguments]    ${up}    ${inside}
    ${mine} =    CGNAT Mappings For    ${up}    ${inside}
    Length Should Be    ${mine}    1    ${inside} on ${up} has ${mine}
    RETURN    ${mine}[0]

No CGNAT Mapping For
    [Arguments]    ${up}    ${inside}
    ${mine} =    CGNAT Mappings For    ${up}    ${inside}
    Should Be Empty    ${mine}    ${inside} on ${up} still has ${mine}

CGNAT Mapping Blocks
    [Documentation]    The mapping's blocks as (outside, port-start,
    ...    port-end) tuples by address and first port: what both
    ...    members must hold alike and the subscriber's state must show,
    ...    in the order `Subscriber NAT Blocks` gives.
    [Arguments]    ${up}    ${inside}
    ${m} =    CGNAT Mapping For    ${up}    ${inside}
    ${blocks} =    Evaluate    sorted((b['outside'], int(b['port-start']), int(b['port-end'])) for b in $m['blocks'])
    RETURN    ${blocks}

CGNAT Mapping Should Hold
    [Documentation]    The mapping of the inside address on the member is
    ...    in the pool with that many blocks, every one on the outside
    ...    address when one is named (paired pooling, rfc4787 REQ-2).
    [Arguments]    ${up}    ${inside}    ${pool_id}    ${n_blocks}    ${outside}=${EMPTY}
    ${m} =    CGNAT Mapping For    ${up}    ${inside}
    Should Be Equal As Integers    ${m}[pool]    ${pool_id}    ${inside} on ${up} is in pool ${m}[pool]: ${m}
    Length Should Be    ${m}[blocks]    ${n_blocks}    ${inside} on ${up} holds ${m}[blocks]
    IF    '${outside}' != ''
        ${other} =    Evaluate    [b for b in $m['blocks'] if b['outside'] != '${outside}']
        Should Be Empty    ${other}    ${inside} on ${up} holds a block off ${outside}: ${m}[blocks]
    END

CGNAT Sessions For
    [Documentation]    The translation sessions of one inside address on
    ...    the member, from `show cgnat sessions <address>` (the plugin
    ...    prints ports in host order), a dictionary each: thread, proto
    ...    (udp, tcp, icmp), inside, inside-port, remote, remote-port,
    ...    outside, outside-port, tcp-state (empty for udp and icmp),
    ...    in2out, out2in and idle seconds. The plugin's filter matches
    ...    the outside address too, so the inside is matched again here.
    [Arguments]    ${up}    ${inside}
    ${out} =    Execute VPP Command    ${up}    show cgnat sessions ${inside}
    ${sessions} =    Evaluate    [dict(thread=int(m[0]), proto=m[1], inside=m[2], *\*{'inside-port': int(m[3])}, remote=m[4], *\*{'remote-port': int(m[5])}, outside=m[6], *\*{'outside-port': int(m[7]), 'tcp-state': m[8]}, in2out=int(m[9]), out2in=int(m[10]), idle=int(m[11])) for m in re.findall(r'thread (\\d+) (udp|tcp|icmp) (\\S+):(\\d+) -> (\\S+):(\\d+) as (\\S+):(\\d+)(?: (closed|trans-out|trans-in|established|fin-out|fin-in|closing))? in2out (\\d+) out2in (\\d+) idle (\\d+)s', $out) if m[2] == $inside]    modules=re
    RETURN    ${sessions}

CGNAT Session Ports For
    [Documentation]    The outside port of every session of the inside
    ...    address keyed by (proto, inside port): what the keyed port
    ...    choice (ADR 0062 point 7) must reproduce on the other member
    ...    after a switchover and after the sessions are cleared.
    [Arguments]    ${up}    ${inside}
    ${sessions} =    CGNAT Sessions For    ${up}    ${inside}
    ${ports} =    Evaluate    {(s['proto'], s['inside-port']): (s['outside'], s['outside-port']) for s in $sessions}
    RETURN    ${ports}

CGNAT Session Count For Should Be
    [Arguments]    ${up}    ${inside}    ${expected}
    ${sessions} =    CGNAT Sessions For    ${up}    ${inside}
    Length Should Be    ${sessions}    ${expected}    ${inside} on ${up} has ${sessions}

CGNAT Session Count For Should Exceed
    [Arguments]    ${up}    ${inside}    ${previous}
    ${sessions} =    CGNAT Sessions For    ${up}    ${inside}
    ${n} =    Get Length    ${sessions}
    Should Be True    ${n} > ${previous}    ${inside} on ${up} still has ${n} sessions

Port Should Be In A Block
    [Documentation]    The outside address and port lie inside one of
    ...    the blocks given as (outside, port-start, port-end) tuples:
    ...    the translation used the subscriber's own allocation and no
    ...    other (TR-459.2 3.3.1).
    [Arguments]    ${blocks}    ${outside}    ${port}
    # The generator's scope sees no $variable (Robot evaluates it with
    # the variables as locals), so the two scalars are spliced in.
    ${in} =    Evaluate    any(b[0] == '${outside}' and int(b[1]) <= int('${port}') <= int(b[2]) for b in $blocks)
    Should Be True    ${in}    ${outside}:${port} lies in none of ${blocks}

Subscriber NAT Block
    [Documentation]    The session's nat block of its counters over gNMI
    ...    (CGN-89, CGN-91; design/cgnat.md "The tree"): pool, blocks,
    ...    active-sessions, ports-in-use, the translations and drops
    ...    from the forwarding member's last report, by session id,
    ...    never a handle; fails while the session has none.
    [Arguments]    ${cp}    ${id}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${counters} =    Subscriber Block    ${state}    counters
    ${nat} =    Subscriber Block    ${counters}    nat
    RETURN    ${nat}

Subscriber NAT Blocks
    [Documentation]    The session's allocated blocks as (outside,
    ...    port-start, port-end) tuples by address and first port. The
    ...    tree lists a keyed list by its keys as text, so a block that
    ...    starts at 9344 comes after one that starts at 62592: a case
    ...    that reads the list in the tree's order fails for the
    ...    subscribers whose first port has four digits and a leading
    ...    7, 8 or 9 (the nightly of 2026-12-01, tests/38). Sorted here,
    ...    a deterministic block is before the dynamic range's.
    [Arguments]    ${cp}    ${id}
    ${nat} =    Subscriber NAT Block    ${cp}    ${id}
    ${blocks} =    Evaluate    sorted((b['state']['outside-address'], int(b['state']['port-start']), int(b['state']['port-end'])) for b in $nat.get('blocks', {}).get('block', []))
    RETURN    ${blocks}

Subscriber NAT Blocks Should Be
    [Arguments]    ${cp}    ${id}    ${n_blocks}
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${id}
    Length Should Be    ${blocks}    ${n_blocks}    ${id} holds ${blocks}

Subscriber NAT Pool Should Be
    [Arguments]    ${cp}    ${id}    ${pool}
    ${nat} =    Subscriber NAT Block    ${cp}    ${id}
    Should Be Equal    ${nat}[pool]    ${pool}    ${id} is in pool ${nat}[pool]

Subscriber Should Have No NAT Block
    [Documentation]    An untranslated session carries no nat block in
    ...    its counters; before the member's first report it has no
    ...    counters block at all (rfc8342 5.3), which is no nat block.
    [Arguments]    ${cp}    ${id}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${counters} =    Evaluate    next((v for k, v in $state.items() if k == 'counters' or k.endswith(':counters')), {})
    ${nat} =    Evaluate    [k for k in $counters if k == 'nat' or k.endswith(':nat')]
    Should Be Empty    ${nat}    ${id} carries a nat block: ${counters}

NAT Pool State
    [Documentation]    A pool's state container (design/cgnat.md "The
    ...    tree"): the applied settings, the allocator's addresses,
    ...    blocks-total, blocks-allocated, subscribers, usage-percent
    ...    and port-key-set (never the key); an empty dictionary when
    ...    the CP has no such pool.
    [Arguments]    ${cp}    ${name}
    ${state} =    State Container    ${cp}    /nat/pools/pool[name=${name}]/state
    RETURN    ${state}

NAT Pool Member State
    [Documentation]    One user plane's last status report of the pool
    ...    under the pool's state: sessions, max-sessions, the
    ...    translations, the drops and the handoffs, summed over its
    ...    workers; empty before its first report.
    [Arguments]    ${cp}    ${name}    ${logical_up}
    ${state} =    State Container    ${cp}    /nat/pools/pool[name=${name}]/state/user-planes/user-plane[name=${logical_up}]/state
    RETURN    ${state}

NAT Pool Member Should Translate
    [Documentation]    The member reported the pool with sessions live
    ...    and packets translated both ways.
    [Arguments]    ${cp}    ${name}    ${logical_up}
    ${s} =    NAT Pool Member State    ${cp}    ${name}    ${logical_up}
    Should Be True    int($s.get('sessions', 0)) > 0 and int($s.get('translations-in2out', 0)) > 0 and int($s.get('translations-out2in', 0)) > 0    ${logical_up} reports ${name} as ${s}

Member Should Own Local Address
    [Documentation]    ADR 0069 point 2: bng_srg on the member holds the
    ...    address for the group, in the table given (0 is the default
    ...    instance's), whatever the group's state there.
    [Arguments]    ${up}    ${group}    ${address}    ${table}=0
    ${out} =    Execute VPP Command    ${up}    show bng srg local-address
    ${pattern} =    Replace String    ${address}    .    \\.
    Should Match Regexp    ${out}    (?m)^${group}\\s+${table}\\s+${pattern}\\s*$    ${up} does not hold ${address} for ${group}: ${out}

L2TP Sessions In VPP
    [Documentation]    Sessions bng_l2tp holds, a LAC's bridge members
    ...    and an LNS's sessions alike, from its own CLI ("N
    ...    session(s), N keepalive events sent, ..." heads the listing).
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_l2tp sessions
    ${n} =    Get Regexp Matches    ${out}    (\\d+) session\\(s\\)    1
    Should Not Be Empty    ${n}    bng_l2tp did not answer: ${out}
    RETURN    ${n}[0]

L2TP Sessions Of Tunnels In VPP
    [Documentation]    The sessions bng_l2tp's tunnels carry, summed
    ...    from `show bng_l2tp tunnels` ("... vrf N, N session(s)" a
    ...    tunnel): a count that walks the tunnels and never the
    ...    sessions, which `show bng_l2tp sessions` prints one by one
    ...    with the workers stopped. Zero with no tunnel.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_l2tp tunnels
    ${total} =    Evaluate    sum(int(n) for n in re.findall(r', (\\d+) session\\(s\\)', $out))    modules=re
    RETURN    ${total}

L2TP Sessions In VPP Should Be
    [Arguments]    ${up}    ${expected}
    ${n} =    L2TP Sessions In VPP    ${up}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} l2tp sessions, want ${expected}

Wait For L2TP Sessions In VPP
    [Arguments]    ${up}    ${expected}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    L2TP Sessions In VPP Should Be    ${up}    ${expected}

L2TP Keepalive Events Sent
    [Documentation]    Keepalive timeouts bng_l2tp reported to the agent
    ...    since its dataplane started (the echo offload's failure, ADR
    ...    0034 point 3 as bng_l2tp carries it), from the listing's
    ...    header; it outlives the session it was for.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_l2tp sessions
    ${n} =    Get Regexp Matches    ${out}    (\\d+) keepalive events sent    1
    Should Not Be Empty    ${n}    bng_l2tp did not answer: ${out}
    RETURN    ${n}[0]

L2TP Session Show Block
    [Documentation]    The lines `show bng_l2tp sessions` prints for one
    ...    session, by the two session ids of its "[n] tunnel N id N
    ...    peer-id N" line (the CP's and the peer's, never the pool
    ...    index), cut before the next session's; fails when the member
    ...    holds no such session.
    [Arguments]    ${up}    ${local_id}    ${peer_id}
    ${out} =    Execute VPP Command    ${up}    show bng_l2tp sessions
    ${block} =    Evaluate    (re.search(r'(?ms)^\\[\\d+\\] tunnel \\d+ id ${local_id} peer-id ${peer_id}\\b.*?(?=^\\[\\d+\\] |\\Z)', $out) or [''])[0]    modules=re
    Should Not Be Empty    ${block}    ${up} holds no l2tp session ${local_id} with peer id ${peer_id}: ${out}
    RETURN    ${block}

L2TP Session Echo In VPP
    [Documentation]    The echo offload of one LNS session as bng_l2tp
    ...    prints it ("echo every Ns, N misses allowed, ..., missed N,
    ...    N sent, N timeouts"): interval, misses, missed, sent and
    ...    timeouts as integers, and timed-out; fails while the session
    ...    has no offload (installed at the ICCN with it off, ADR 0087
    ...    point 1, until Commit turns it on).
    [Arguments]    ${up}    ${local_id}    ${peer_id}
    ${block} =    L2TP Session Show Block    ${up}    ${local_id}    ${peer_id}
    ${m} =    Get Regexp Matches    ${block}    echo every (\\d+)s, (\\d+) misses allowed, .*missed (\\d+)( TIMED OUT)?, (\\d+) sent, (\\d+) timeouts    1    2    3    4    5    6
    Should Not Be Empty    ${m}    the session has no echo offload: ${block}
    ${echo} =    Evaluate    {'interval': int($m[0][0]), 'misses': int($m[0][1]), 'missed': int($m[0][2]), 'timed-out': bool($m[0][3]), 'sent': int($m[0][4]), 'timeouts': int($m[0][5])}
    RETURN    ${echo}

L2TP Session Packets In VPP
    [Documentation]    One session's packet counters as bng_l2tp prints
    ...    them: rx and tx (IPv4 decapsulated from and encapsulated to
    ...    the peer) and rx6 and tx6.
    [Arguments]    ${up}    ${local_id}    ${peer_id}
    ${block} =    L2TP Session Show Block    ${up}    ${local_id}    ${peer_id}
    ${v4} =    Get Regexp Matches    ${block}    rx (\\d+) packets \\d+ bytes, tx (\\d+) packets    1    2
    ${v6} =    Get Regexp Matches    ${block}    rx6 (\\d+) packets \\d+ bytes, tx6 (\\d+) packets    1    2
    Should Not Be Empty    ${v4}    no packet counters in: ${block}
    Should Not Be Empty    ${v6}    no IPv6 packet counters in: ${block}
    ${counts} =    Evaluate    {'rx': int($v4[0][0]), 'tx': int($v4[0][1]), 'rx6': int($v6[0][0]), 'tx6': int($v6[0][1])}
    RETURN    ${counts}

L2TP Tunnel Show Block
    [Documentation]    The lines `show bng_l2tp tunnels` prints for the
    ...    tunnel with the local tunnel id (the CP's, never the pool
    ...    index): its "[n] <local> id N to <peer> port N id N vrf N, N
    ...    session(s)" line and what follows, cut before the next
    ...    tunnel's; fails when the member holds no such tunnel.
    [Arguments]    ${up}    ${local_tunnel_id}
    ${out} =    Execute VPP Command    ${up}    show bng_l2tp tunnels
    ${block} =    Evaluate    (re.search(r'(?ms)^\\[\\d+\\] \\S+ id ${local_tunnel_id} to .*?(?=^\\[\\d+\\] |\\Z)', $out) or [''])[0]    modules=re
    Should Not Be Empty    ${block}    ${up} holds no l2tp tunnel ${local_tunnel_id}: ${out}
    RETURN    ${block}

L2TP Circuit Counters In VPP
    [Documentation]    The counters of the tunnel group's circuit that
    ...    lists the peer prefix, from `show bng_l2tp circuits` ("[n]
    ...    <local> vrf N peers <prefix> ...", then " name value" pairs):
    ...    setup-rx (tunnel id zero messages redirected to the CP),
    ...    setup-limited (dropped by the circuit's own rate limit, ADR
    ...    0080 point 3) and peer-refused, as integers by name. The
    ...    circuit is found by its peer, which the operator configured;
    ...    its index is the member's own.
    [Arguments]    ${up}    ${prefix}
    ${out} =    Execute VPP Command    ${up}    show bng_l2tp circuits
    ${block} =    Evaluate    (re.search(r'(?ms)^\\[\\d+\\] \\S+ vrf \\d+ peers[^\\n]* ' + re.escape('${prefix}') + r'(?![\\d.]).*?(?=^\\[\\d+\\] |\\Z)', $out) or [''])[0]    modules=re
    Should Not Be Empty    ${block}    ${up} holds no l2tp circuit with peer ${prefix}: ${out}
    ${counters} =    Evaluate    {name: int(value) for name, value in re.findall(r'\\b(setup-rx|setup-limited|peer-refused) (\\d+)', $block)}    modules=re
    RETURN    ${counters}

L2TP Circuits Counter Total In VPP
    [Documentation]    One circuit counter summed over every tunnel
    ...    group's circuit on the member: what a drop that belongs to
    ...    no one circuit's peers is read by.
    [Arguments]    ${up}    ${name}
    ${out} =    Execute VPP Command    ${up}    show bng_l2tp circuits
    ${total} =    Evaluate    sum(int(v) for v in re.findall(r'\\b${name} (\\d+)', $out))    modules=re
    RETURN    ${total}

Agent Threads Should Run On
    [Documentation]    Every thread of the UP's agent is allowed on
    ...    exactly ${cpus} (a Linux CPU list) and the agent runs at
    ...    ${nice}: on the CPUs its dataplane leaves spare at 0, or on
    ...    the main thread's at 19 with workers (ADR 0102, ADR 0101).
    [Arguments]    ${up}    ${cpus}    ${nice}
    ${out} =    Docker Exec Should Succeed    ${up}
    ...    p=$(pidof osvbng-up); for t in /proc/$p/task/*; do taskset -cp \${t##*/}; done | sed "s/.*: //" | sort -u; echo nice; cut -d" " -f19 /proc/$p/stat
    ${lists}    ${ni} =    Split String    ${out}    nice
    Should Be Equal As Strings    ${lists.strip()}    ${cpus}    the agent's threads may run on ${lists.strip()}, not only on ${cpus}
    Should Be Equal As Integers    ${ni.strip()}    ${nice}    the agent runs at nice ${ni.strip()}
