# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The lab's gNMI reader (ADR 0044 point 11): gnmic from
...                 the pinned container in the CP's netns, wrapped so a
...                 suite reads the operational state tree as an operator
...                 would, never the CP's log, where the fact is the CP's
...                 (research/operational-state.md, the show-path
...                 checklist). The subscriber keywords read the
...                 subscribers tree (design/operational-state.md "The
...                 subscribers tree"); a watch is gnmic subscribe
...                 ON_CHANGE in the background (lib/gnmi-watch.sh) read
...                 back by lib/gnmi-updates.py.
Library             OperatingSystem
Library             String
Library             Collections
Library             Process

*** Keywords ***
Get State
    [Documentation]    gnmic's JSON for one Get of the path with the
    ...    type (state by default); fails when the CP refuses it.
    [Arguments]    ${cp}    ${path}    ${type}=state
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    ${CURDIR}/lib/gnmi-get.sh ${cp} '${path}' ${type}
    Should Be Equal As Integers    ${rc}    0    gNMI Get of ${path} refused: ${out}
    RETURN    ${out}

State Leaf
    [Documentation]    The value of one leaf of type STATE, as JSON
    ...    decodes it (a boolean, a number, a string); a 64-bit integer
    ...    arrives as a string per RFC 7951.
    [Arguments]    ${cp}    ${path}
    ${out} =    Get State    ${cp}    ${path}
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${value}

State Leaf Should Be
    [Arguments]    ${cp}    ${path}    ${expected}
    ${value} =    State Leaf    ${cp}    ${path}
    Should Be Equal As Strings    ${value}    ${expected}    ${path} reads ${value}, want ${expected}

Wait For State Leaf
    [Documentation]    Waits until the leaf reads the expected value;
    ...    an absent leaf (the CP answers NotFound) is a retry.
    [Arguments]    ${cp}    ${path}    ${expected}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    State Leaf Should Be    ${cp}    ${path}    ${expected}

UP Should Be Converged
    [Documentation]    The UP applied what its mirror holds, as it last
    ...    reported (UPS-15): its generations are the SCi's, the
    ...    entities the CP placed, not the configuration's (ADR 0022
    ...    point 4).
    [Arguments]    ${cp}    ${logical_up}
    ${applied} =    State Leaf    ${cp}    /user-planes/user-plane[name=${logical_up}]/state/applied-generation
    ${mirror} =    State Leaf    ${cp}    /user-planes/user-plane[name=${logical_up}]/state/mirror-generation
    Should Be Equal As Strings    ${applied}    ${mirror}    ${logical_up} applied ${applied}, mirror holds ${mirror}

Component Applied Generation
    [Documentation]    The generation a component reports applied
    ...    (system/components, CFG-46), as a string.
    [Arguments]    ${cp}    ${component}
    ${gen} =    State Leaf    ${cp}    /system/components/component[name=${component}]/state/applied-generation
    RETURN    ${gen}

Every Component Should Report
    [Documentation]    Every component in system/components reports the
    ...    generation applied with an empty diff and no error.
    [Arguments]    ${cp}    ${generation}
    ${out} =    Get State    ${cp}    /system/components
    ${components} =    Evaluate    json.loads($out)[0]['updates'][0]['values']['system/components']['component']    modules=json
    FOR    ${c}    IN    @{components}
        Should Be Equal As Strings    ${c}[state][applied-generation]    ${generation}
        ...    ${c}[name] applied ${c}[state][applied-generation], want ${generation}
        Should Be Equal As Integers    ${c}[state][last-diff-size]    0    ${c}[name] has a diff left
        Dictionary Should Not Contain Key    ${c}[state]    last-error    ${c}[name] reports an error
    END

Subscribers Over gNMI
    [Documentation]    The entries of the subscribers tree as one Get of
    ...    type STATE returns them (OS-40: every session the shard holds,
    ...    once, whatever member forwards it), as decoded JSON.
    [Arguments]    ${cp}
    ${out} =    Get State    ${cp}    /subscriber-management/subscribers
    ${entries} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]['subscriber']    modules=json
    RETURN    ${entries}

Subscribers Over gNMI Should Be
    [Arguments]    ${cp}    ${expected}
    ${entries} =    Subscribers Over gNMI    ${cp}
    Length Should Be    ${entries}    ${expected}    ${entries} entries in the subscribers tree

Wait For Subscribers Over gNMI
    [Arguments]    ${cp}    ${expected}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Subscribers Over gNMI Should Be    ${cp}    ${expected}

Subscriber IDs Over gNMI
    [Arguments]    ${cp}
    ${entries} =    Subscribers Over gNMI    ${cp}
    ${ids} =    Evaluate    [e['id'] for e in $entries]
    RETURN    ${ids}

Subscriber State
    [Documentation]    One session's state container as JSON decodes it;
    ...    the blocks the other modules augment carry their module's
    ...    prefix under JSON_IETF ("osvbng-ipam:ipv6-lease").
    [Arguments]    ${cp}    ${id}
    ${out} =    Get State    ${cp}    /subscriber-management/subscribers/subscriber[id=${id}]/state
    ${state} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${state}

Subscriber Block
    [Documentation]    A block of the state container by its plain name,
    ...    whichever module prefix JSON_IETF put on it; fails when absent.
    [Arguments]    ${state}    ${name}
    # The name is spliced in as text: a Robot variable is not visible
    # inside a Python generator's own scope.
    ${block} =    Evaluate    next(v for k, v in $state.items() if k == '${name}' or k.endswith(':${name}'))
    RETURN    ${block}

Subscriber Leaf
    [Arguments]    ${cp}    ${id}    ${leaf}
    ${state} =    Subscriber State    ${cp}    ${id}
    RETURN    ${state}[${leaf}]

Subscriber Leaf Should Be
    [Arguments]    ${cp}    ${id}    ${leaf}    ${expected}
    ${value} =    Subscriber Leaf    ${cp}    ${id}    ${leaf}
    Should Be Equal As Strings    ${value}    ${expected}    ${id} ${leaf} reads ${value}, want ${expected}

Wait For Subscriber Leaf
    [Arguments]    ${cp}    ${id}    ${leaf}    ${expected}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Subscriber Leaf Should Be    ${cp}    ${id}    ${leaf}    ${expected}

Every Subscriber Should Read
    [Documentation]    Every entry's leaf reads the value (OS-28: the
    ...    forwarding member after a switchover, on every session).
    [Arguments]    ${cp}    ${leaf}    ${expected}    ${count}=${EMPTY}
    ${entries} =    Subscribers Over gNMI    ${cp}
    IF    '${count}' != ''
        Length Should Be    ${entries}    ${count}    ${entries} entries, want ${count}
    END
    FOR    ${e}    IN    @{entries}
        Should Be Equal As Strings    ${e}[state][${leaf}]    ${expected}    ${e}[id] ${leaf} reads ${e}[state][${leaf}], want ${expected}
    END

Subscriber Counters
    [Documentation]    The session's counters block and the timestamp of
    ...    the Notification that carried it, which is the block's
    ...    collected-at (OS-10); fails while no member has reported.
    [Arguments]    ${cp}    ${id}
    ${out} =    Get State    ${cp}    /subscriber-management/subscribers/subscriber[id=${id}]/state/counters
    ${counters} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    ${timestamp} =    Evaluate    json.loads($out)[0]['timestamp']    modules=json
    RETURN    ${counters}    ${timestamp}

Subscriber Counters Should Exceed
    [Documentation]    A later report moved the packet counters and the
    ...    collection time past the earlier one (OS-7).
    [Arguments]    ${cp}    ${id}    ${in-packets}    ${collected-at}
    ${counters}    ${ts} =    Subscriber Counters    ${cp}    ${id}
    Should Be True    int($counters['in-packets']) > ${in-packets}    in-packets ${counters}[in-packets] did not pass ${in-packets}
    Should Be True    int($counters['collected-at']) > ${collected-at}    collected-at ${counters}[collected-at] did not pass ${collected-at}
    Should Be Equal As Integers    ${ts}    ${counters}[collected-at]    the Notification is stamped ${ts}, the block was collected at ${counters}[collected-at]

Start gNMI Watch
    [Documentation]    gnmic subscribe ON_CHANGE on the path, in the
    ...    background under a name the stop uses; returns once the
    ...    initial updates are on disk. With a sample interval the
    ...    subscription is SAMPLE at it instead.
    [Arguments]    ${cp}    ${path}    ${name}    ${sample}=${EMPTY}
    # Under the checkout's own log directory, never /tmp: a fixed /tmp
    # name written by one user is a file the runner user cannot
    # overwrite (the first nightly, 2026-11-25: PermissionError on
    # osvbng-watch-members.json left by an operator's run).
    ${file} =    Set Variable    ${TEST_LOG_DIR}/osvbng-watch-${name}.json
    Create Directory    ${TEST_LOG_DIR}
    Remove File    ${file}
    Run And Return Rc And Output    docker rm -f osvbng-watch-${name}
    ${handle} =    Start Process    ${CURDIR}/lib/gnmi-watch.sh    ${cp}    ${path}    ${file}    osvbng-watch-${name}    ${sample}
    Wait Until Keyword Succeeds    30s    0.5s    Watch File Has Content    ${file}
    RETURN    ${handle}

Watch File Has Content
    [Arguments]    ${file}
    ${size} =    Get File Size    ${file}
    Should Be True    ${size} > 0    the watch has written nothing yet

Watch Updates
    [Documentation]    Every leaf update the watch has written so far,
    ...    one line each: "<timestamp> <path> <json value>".
    [Arguments]    ${name}
    ${rc}    ${out} =    Run And Return Rc And Output    python3 ${CURDIR}/lib/gnmi-updates.py ${TEST_LOG_DIR}/osvbng-watch-${name}.json
    Should Be Equal As Integers    ${rc}    0    ${out}
    @{lines} =    Split To Lines    ${out}
    RETURN    ${lines}

Watch Updates Of Leaf With Value
    [Documentation]    How many updates of the leaf carried the value.
    [Arguments]    ${name}    ${leaf}    ${value}
    ${lines} =    Watch Updates    ${name}
    ${n} =    Evaluate    sum(1 for l in $lines if '/${leaf} ' in l and l.endswith(' ' + json.dumps('${value}')))    modules=json
    RETURN    ${n}

Watch Should Have Updates Of Leaf With Value
    [Arguments]    ${name}    ${leaf}    ${value}    ${at-least}
    ${n} =    Watch Updates Of Leaf With Value    ${name}    ${leaf}    ${value}
    Should Be True    ${n} >= ${at-least}    ${n} updates of ${leaf} read ${value}, want at least ${at-least}

Stop gNMI Watch
    [Arguments]    ${name}    ${handle}
    Run And Return Rc And Output    docker stop -t 1 osvbng-watch-${name}
    Wait For Process    ${handle}    timeout=15s
    ${lines} =    Watch Updates    ${name}
    RETURN    ${lines}

Watch First Update Of
    [Documentation]    The position (from 0) of the first update of the
    ...    leaf under the entry fragment that carried the value, -1 for
    ...    none: what ordered two members' moves (4.5.47.2).
    [Arguments]    ${name}    ${fragment}    ${leaf}    ${value}
    ${lines} =    Watch Updates    ${name}
    ${i} =    Evaluate    next((i for i, l in enumerate($lines) if '${fragment}' in l and '/${leaf} ' in l and l.endswith(' ' + json.dumps('${value}'))), -1)    modules=json
    RETURN    ${i}

State Leaf Or Empty
    [Documentation]    A leaf's value, or empty when the CP has no such
    ...    leaf: nothing is in use there yet (ADR 0044 point 6).
    [Arguments]    ${cp}    ${path}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    ${CURDIR}/lib/gnmi-get.sh ${cp} '${path}' state
    IF    ${rc} != 0    RETURN    ${EMPTY}
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${value}

State Container
    [Documentation]    A container's content as JSON decodes it, an
    ...    empty dictionary when the CP has no such node.
    [Arguments]    ${cp}    ${path}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    ${CURDIR}/lib/gnmi-get.sh ${cp} '${path}' state
    IF    ${rc} != 0    RETURN    ${{ {} }}
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${value}

Member State
    [Documentation]    A member's state container in its group (OS-27,
    ...    ADR 0044 point 6): requested-state as the CP placed it,
    ...    operational-state, condition and detail as the member last
    ...    reported, beside the re-exported settings; a leaf the CP has
    ...    nothing for is absent.
    [Arguments]    ${cp}    ${logical_up}    ${srg}=srg-1
    ${state} =    State Container    ${cp}    /access/resilience-groups/resilience-group[name=${srg}]/members/member[user-plane=${logical_up}]/state
    RETURN    ${state}

Member Leaf
    [Documentation]    One leaf of the member's state, empty when absent.
    [Arguments]    ${cp}    ${logical_up}    ${leaf}    ${srg}=srg-1
    ${state} =    Member State    ${cp}    ${logical_up}    ${srg}
    ${value} =    Evaluate    $state.get('${leaf}', '')
    RETURN    ${value}

Member Leaf Should Be
    [Arguments]    ${cp}    ${logical_up}    ${leaf}    ${expected}    ${srg}=srg-1
    ${value} =    Member Leaf    ${cp}    ${logical_up}    ${leaf}    ${srg}
    Should Be Equal As Strings    ${value}    ${expected}    ${logical_up} ${leaf} reads "${value}", want ${expected}

Wait For Member State
    [Documentation]    Waits until the member's operational-state reads
    ...    the expected value.
    [Arguments]    ${cp}    ${logical_up}    ${expected}    ${timeout}=30s    ${srg}=srg-1
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Member Leaf Should Be    ${cp}    ${logical_up}    operational-state    ${expected}    ${srg}

Group Active Member
    [Documentation]    The group's requested active member (the
    ...    re-exported active-member the Promoter's commit moves too).
    [Arguments]    ${cp}    ${srg}=srg-1
    ${member} =    State Leaf    ${cp}    /access/resilience-groups/resilience-group[name=${srg}]/state/active-member
    RETURN    ${member}

Show
    [Documentation]    One Get on the osvbng-show origin (ADR 0038 point
    ...    8, ADR 0044 point 5): the UP's answer decoded, the routing
    ...    stack's JSON for a routing show, the driver's dump for a
    ...    dataplane one (srg, pppoe-sessions, pppoe-interfaces,
    ...    errors, punt); fails when the CP refuses it (the UP not
    ...    associated, a plugin it lacks).
    [Arguments]    ${cp}    ${show}    ${logical_up}    ${instance}=${EMPTY}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    ${CURDIR}/lib/show-cp.sh ${cp} ${show} ${logical_up} ${instance}
    Should Be Equal As Integers    ${rc}    0    show ${show} on ${logical_up} refused: ${out}
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${value}

Show Rows Matching
    [Documentation]    The rows of a show whose field equals the value
    ...    (a second field and value narrow further).
    [Arguments]    ${rows}    ${field}    ${value}    ${field2}=${EMPTY}    ${value2}=${EMPTY}
    ${found} =    Evaluate    [r for r in $rows if r.get('${field}') == '''${value}''' and ('${field2}' == '' or r.get('${field2}') == '''${value2}''')]
    RETURN    ${found}

Pool State
    [Documentation]    A pool's state (OS-38): the re-exported settings
    ...    with allocated and free as the allocator counts them.
    [Arguments]    ${cp}    ${kind}    ${name}
    # The bracket escaped: Robot reads "${kind}[" as an item access.
    ${state} =    State Container    ${cp}    /subscriber-management/${kind}s/${kind}\[name=${name}]/state
    RETURN    ${state}

Pool Should Hold
    [Arguments]    ${cp}    ${kind}    ${name}    ${allocated}    ${free}
    ${state} =    Pool State    ${cp}    ${kind}    ${name}
    Should Be Equal As Integers    ${state}[allocated]    ${allocated}    ${kind} ${name} allocated ${state}[allocated], want ${allocated}
    Should Be Equal As Integers    ${state}[free]    ${free}    ${kind} ${name} free ${state}[free], want ${free}

Server State
    [Documentation]    A RADIUS server's state under its group (OS-38):
    ...    the counters it has moved, dead-since while it is dead.
    [Arguments]    ${cp}    ${group}    ${address}
    ${state} =    State Container    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=${group}]/servers/server[address=${address}]/state
    RETURN    ${state}

Server Should Be Dead
    [Arguments]    ${cp}    ${group}    ${address}
    ${state} =    Server State    ${cp}    ${group}    ${address}
    Dictionary Should Contain Key    ${state}    dead-since    ${address} has no dead-since: ${state}

Server Should Be Alive
    [Arguments]    ${cp}    ${group}    ${address}
    ${state} =    Server State    ${cp}    ${group}    ${address}
    Dictionary Should Not Contain Key    ${state}    dead-since    ${address} is still dead: ${state}

Relay Server State
    [Documentation]    An ipoe profile's upstream server's state for a
    ...    family (DH4-64): forwarded, replies, timeouts, last-reply-at.
    [Arguments]    ${cp}    ${profile}    ${family}    ${address}
    ${state} =    State Container    ${cp}    /subscriber-management/ipoe/profiles/profile[name=${profile}]/${family}/servers/server[address=${address}]/state
    RETURN    ${state}

Counters Of
    [Documentation]    A counters container as JSON decodes it (a
    ...    frontend's statistics/state/counters, a server's or a group's
    ...    state/counters); a counter never moved is absent.
    [Arguments]    ${cp}    ${path}
    ${counters} =    State Container    ${cp}    ${path}
    RETURN    ${counters}

Counter Of
    [Documentation]    One counter's value, 0 when it never moved. A
    ...    counter another module augments in (osvbng-nat's) carries its
    ...    module prefix in JSON_IETF, so the name matches with or
    ...    without one.
    [Arguments]    ${cp}    ${path}    ${name}
    ${counters} =    Counters Of    ${cp}    ${path}
    ${n} =    Evaluate    int(next((v for k, v in $counters.items() if k == '${name}' or k.endswith(':${name}')), 0))
    RETURN    ${n}

Drop Count
    [Documentation]    One reason's count in a module's drops list
    ...    (the module's root path), 0 when the reason never counted.
    [Arguments]    ${cp}    ${module}    ${reason}
    ${n} =    State Leaf Or Empty    ${cp}    ${module}/drops/drop[reason=${reason}]/state/count
    ${n} =    Evaluate    int($n) if str($n) != '' else 0
    RETURN    ${n}

Invoke Action
    [Documentation]    One operator action through the mi service's
    ...    Action RPC (ADR 0044 point 8, lib/gnmi-action.sh): the keyed
    ...    path of the action, its input as a JSON object; returns the
    ...    output decoded; fails when the CP refuses the action.
    [Arguments]    ${cp}    ${path}    ${input}=${EMPTY}
    ${result} =    Run Process    ${CURDIR}/lib/gnmi-action.sh    ${cp}    ${path}    ${input}
    Should Be Equal As Integers    ${result.rc}    0    action ${path} refused: ${result.stdout} ${result.stderr}
    ${output} =    Evaluate    json.loads(json.loads($result.stdout)['output'])    modules=json
    RETURN    ${output}

Invoke Action Should Fail
    [Documentation]    The CP refuses the action with the gRPC status
    ...    code named (NotFound, FailedPrecondition, ...).
    [Arguments]    ${cp}    ${path}    ${code}    ${input}=${EMPTY}
    ${result} =    Run Process    ${CURDIR}/lib/gnmi-action.sh    ${cp}    ${path}    ${input}
    Should Not Be Equal As Integers    ${result.rc}    0    action ${path} was not refused: ${result.stdout}
    Should Contain    ${result.stdout}${result.stderr}    Code: ${code}

Watch Should Have Delete Of
    [Documentation]    The watch carries a delete whose path holds the
    ...    fragment (an entry gone from the tree, OS-13).
    [Arguments]    ${name}    ${fragment}
    ${lines} =    Watch Updates    ${name}
    ${n} =    Evaluate    sum(1 for l in $lines if '''${fragment}''' in l and l.endswith('<deleted>'))
    Should Be True    ${n} >= 1    no delete of ${fragment} in the watch

No Subscribers Over gNMI
    [Documentation]    The subscribers tree holds no entry: the CP has
    ...    nothing under the list (an absent node reads NotFound, OS-19).
    [Arguments]    ${cp}
    ${state} =    State Container    ${cp}    /subscriber-management/subscribers
    ${entries} =    Evaluate    $state.get('subscriber', []) if isinstance($state, dict) else []
    Length Should Be    ${entries}    0    entries left in the subscribers tree: ${entries}

Accounting State Should Be
    [Documentation]    The session's accounting block reads the state
    ...    (NONE, START_PENDING, STARTED, STOP_PENDING).
    [Arguments]    ${cp}    ${id}    ${expected}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${accounting} =    Subscriber Block    ${state}    accounting
    Should Be Equal As Strings    ${accounting}[state]    ${expected}    ${id} accounting reads ${accounting}[state]

gnmic
    [Documentation]    gnmic from the pinned container on the lab's
    ...    management network (a client off the CP's loopback, the
    ...    shape v0 28 proved), with a suite's certificate directory at
    ...    /tls; returns the process result so a suite asserts a
    ...    refusal as readily as an answer (tests/26-gnmi-tls,
    ...    tests/27-cli-config).
    [Arguments]    ${tls_dir}    @{args}
    ${result} =    Run Process    docker    run    --rm    --network    osvbng-clab    -v    ${tls_dir}:/tls:ro
    ...    ghcr.io/openconfig/gnmic:0.49.0    --timeout    5s    @{args}
    Log    ${result.stdout}\n${result.stderr}
    RETURN    ${result}

gnmic Should Answer
    [Arguments]    ${tls_dir}    @{args}
    ${result} =    gnmic    ${tls_dir}    @{args}
    Should Be Equal As Integers    ${result.rc}    0    gnmic ${args} refused: ${result.stderr}
    RETURN    ${result.stdout}

gnmic Should Be Refused
    [Documentation]    The call fails and, when given, its error names
    ...    the reason (a gRPC code or the CP's message).
    [Arguments]    ${tls_dir}    ${reason}    @{args}
    ${result} =    gnmic    ${tls_dir}    @{args}
    Should Not Be Equal As Integers    ${result.rc}    0    gnmic ${args} was answered: ${result.stdout}
    IF    '${reason}' != ''
        Should Contain    ${result.stderr}    ${reason}    gnmic ${args} refused for another reason: ${result.stderr}
    END

TLS Config Leaf
    [Documentation]    One config leaf through the TLS listener with a
    ...    password user, as JSON decodes it.
    [Arguments]    ${tls_dir}    ${addr}    ${user}    ${password}    ${path}
    ${out} =    gnmic Should Answer    ${tls_dir}    -a    ${addr}    --tls-ca    /tls/ca.pem    --tls-server-name    osvbng-cp
    ...    -u    ${user}    -p    ${password}    get    --type    config    --path    ${path}    -e    json_ietf
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${value}

Subscribe Once Subscriber Ids
    [Documentation]    The ids a Subscribe ONCE of the subscribers tree
    ...    carries (gNMI 3.5.1.5.1; OS-16: one Update per leaf, so the
    ...    id leaf arrives once per entry), in the order sent; the
    ...    sync_response ends the RPC.
    [Arguments]    ${cp}
    ${result} =    Run Process    docker    run    --rm    --network    container:${cp}    ghcr.io/openconfig/gnmic:0.49.0
    ...    -a    127.0.0.1:9339    --insecure    --timeout    30s    subscribe    --mode    once
    ...    --path    /subscriber-management/subscribers    -e    json_ietf    --format    json
    Should Be Equal As Integers    ${result.rc}    0    subscribe once refused: ${result.stderr}
    ${ids} =    Evaluate    re.findall(r'subscriber\\[id=([^\\]]+)\\]/state/id"', $result.stdout)    modules=re
    RETURN    ${ids}
