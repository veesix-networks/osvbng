# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The NETCONF publication suite (vbng #448; ADR 0061 point 12;
research/netconf.md "Addendum", Exit; design/cp-config-and-reconcile.md
"Publication"): an EMS, played by ncclient, subscribes to a CP's events
and state over NETCONF while ten of bngblaster's dual-stack IPoE
subscribers are online on the UP, and netopeer2-cli is the second
subscriber (rfc5277's subscribe, rfc8641's establish-push). A
create-subscription on the NETCONF stream carries rfc6470's
netconf-config-change for a gNMI commit (session-id 0, the frontend in
osvbng-netconf's augment), the session start and end events name the
session, a confirmed commit's start carries its timeout and its revert
is the datastore's own change, a periodic YANG-push carries the
subscribers tree at its cadence, an on-change push carries a session's
arrival as a YANG patch, dampening coalesces a storm into one record
with the last value, a second kind on one session is
operation-not-supported, a subscription ends with its session, a slow
subscriber loses its batches and not the CP, and a CP restart ends
every subscription and the EMS subscribes again (rule 10).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot
Resource            ../netconf.robot

Suite Setup         Deploy Publication Lab
Suite Teardown      Destroy Publication Lab
Test Teardown       Netconf Close All

*** Variables ***
${lab-name}             osvbng-netconf-notif
${lab-file}             ${CURDIR}/35-netconf-notifications.clab.yml
${cp}                   clab-${lab-name}-cp
${up1}                  clab-${lab-name}-up1
${subscribers}          clab-${lab-name}-subscribers
${netopeer2}            clab-${lab-name}-netopeer2
${cover-nodes}          cp up1
${ssh}                  ${CURDIR}/config/ssh
${cp-addr}              172.31.100.10
${port}                 830
${sessions}             10
${system-ns}            urn:v6n:osvbng:system
${sm-ns}                urn:v6n:osvbng:subscriber-management
${sn-ns}                urn:ietf:params:xml:ns:yang:ietf-subscribed-notifications
${yp-ns}                urn:ietf:params:xml:ns:yang:ietf-yang-push
${ncn-ns}               urn:ietf:params:xml:ns:yang:ietf-netconf-notifications
${system-filter}        <system xmlns="${system-ns}"/>
${subscribers-filter}   <subscriber-management xmlns="${sm-ns}"><subscribers/></subscriber-management>
${subscriptions-filter}    <subscriptions xmlns="${sn-ns}"/>
${description}          /system/config/description
# The subscribers tree over YANG-push: ds:operational through the
# subtree filter, the periodic and the on-change triggers in rfc8641's
# shape (periods in centiseconds).
${subscribers-target}   <yp:datastore>ds:operational</yp:datastore><yp:datastore-subtree-filter>${subscribers-filter}</yp:datastore-subtree-filter>
${system-running}       <yp:datastore>ds:running</yp:datastore><yp:datastore-subtree-filter>${system-filter}</yp:datastore-subtree-filter>
${subscriber-target}    /osvbng-subscriber-management:subscriber-management/subscribers/subscriber=

*** Test Cases ***
UP Attaches And Configuration Commits
    [Documentation]    The lab's base: the UP attached, the 34 document
    ...    committed over gNMI, the circuits converged, ten subscribers
    ...    online so the pushes have a tree to carry.
    Wait For UP Attached    ${up1}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}    timeout=120s
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}

A Create-Subscription Carries Netconf-Config-Change For A gNMI Commit
    [Documentation]    NC-62, NC-67, NC-70 to NC-73 (rfc5277 2.1.1, 6.1;
    ...    rfc6470 2.1, 2.2): the hello advertises :notification and
    ...    :interleave and /streams lists NETCONF; create-subscription
    ...    is ok; a gNMI commit is a netconf-config-change naming the
    ...    non-NETCONF session by session-id 0 with the frontend in
    ...    osvbng-netconf's augment and the description leaf as the edit
    ...    replaced; the subscribed session still answers a get-config;
    ...    netopeer2-cli's subscribe sees the same record.
    Connect As Ems
    ${caps} =    Netconf Capabilities    ems
    List Should Contain Value    ${caps}    urn:ietf:params:netconf:capability:notification:1.0
    List Should Contain Value    ${caps}    urn:ietf:params:netconf:capability:interleave:1.0
    ${r} =    Netconf Get    ems    <streams xmlns="${sn-ns}"/>
    Reply Should Be Ok    ${r}    get of the streams
    Should Contain    ${r}[xml]    <name>NETCONF</name>
    ${r} =    Netconf Create Subscription    ems
    Reply Should Be Ok    ${r}    create-subscription
    ${subscribed} =    Count Log Lines    ${cp}    "msg":"netconf create-subscription"
    ${handle} =    Start Netopeer2 Subscribed    ${netopeer2}    connect --host ${cp-addr} --port ${port} --login ems-key    subscribe --out /tmp/notifications.out    40
    Wait For New Log Line    ${cp}    "msg":"netconf create-subscription"    ${subscribed}    timeout=120s
    Commit Description Over gNMI    notify-1
    ${n} =    Netconf Take Event    ems    netconf-config-change
    Should Not Be Empty    ${n}    no netconf-config-change for the gNMI commit
    Should Contain    ${n}    <session-id>0</session-id>
    Should Contain    ${n}    <frontend xmlns="urn:v6n:osvbng:netconf">gnmi</frontend>
    Should Contain    ${n}    <datastore>running</datastore>
    Should Match Regexp    ${n}    <target[^>]*>/osvbng-system:system/osvbng-system:config/osvbng-system:description</target><operation>replace</operation>
    ${r} =    Netconf Get Config    ems    running    ${system-filter}
    Reply Should Be Ok    ${r}    get-config on the subscribed session (interleave)
    Should Contain    ${r}[xml]    notify-1
    ${out} =    Wait For Netopeer2 Output    ${handle}
    Should Contain    ${out}    netconf-config-change    netopeer2-cli's subscription saw no config change: ${out}
    Should Contain    ${out}    <operation>replace</operation>
    Log Line Present    ${cp}    "msg":"netconf notification"    "event":"netconf-config-change"
    Netconf Close    ems

Session Start And End Events Name The Session
    [Documentation]    NC-67, NC-73 (rfc6470 2.2): another session's start
    ...    and its end by close-session, then one ended by kill-session
    ...    with killed-by, reach the subscriber with the username and
    ...    the session-id.
    ${ems} =    Connect As Ems
    ${r} =    Netconf Create Subscription    ems
    Reply Should Be Ok    ${r}    create-subscription
    ${kid} =    Connect As Key User
    ${n} =    Netconf Take Event    ems    netconf-session-start
    Should Contain    ${n}    <username>ems-key</username><session-id>${kid}</session-id><source-host>
    Netconf Close    key
    ${n} =    Netconf Take Event    ems    netconf-session-end
    Should Contain    ${n}    <session-id>${kid}</session-id>
    Should Contain    ${n}    <termination-reason>closed</termination-reason>
    ${kid} =    Connect As Key User
    ${n} =    Netconf Take Event    ems    netconf-session-start
    Should Contain    ${n}    <session-id>${kid}</session-id>
    ${r} =    Netconf Kill    ems    ${kid}
    Reply Should Be Ok    ${r}    kill-session
    ${n} =    Netconf Take Event    ems    netconf-session-end
    Should Contain    ${n}    <session-id>${kid}</session-id>
    Should Contain    ${n}    <killed-by>${ems}</killed-by><termination-reason>killed</termination-reason>
    Run Keyword And Ignore Error    Netconf Drop    key
    Netconf Close    ems

A Confirmed Commit Event Carries Its Timeout And The Revert
    [Documentation]    NC-67, NC-73 (rfc6470 2.2; rfc6241 8.4): a
    ...    confirmed commit from the key session is a
    ...    netconf-config-change naming it and a netconf-confirmed-commit
    ...    start with the timeout; its revert on the timeout is the
    ...    datastore's own change (changed-by server, frontend
    ...    datastore) and a confirmed-commit timeout event.
    Connect As Ems
    ${r} =    Netconf Create Subscription    ems
    Reply Should Be Ok    ${r}    create-subscription
    ${kid} =    Connect As Key User
    Netconf Take Event    ems    netconf-session-start
    ${base} =    Config Leaf    ${cp}    ${description}
    ${r} =    Netconf Edit Config    key    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>unconfirmed</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    key    confirmed=${True}    timeout=2
    Reply Should Be Ok    ${r}    confirmed commit
    ${n} =    Netconf Take Event    ems    netconf-config-change
    Should Contain    ${n}    <username>ems-key</username><session-id>${kid}</session-id>
    Should Contain    ${n}    <frontend xmlns="urn:v6n:osvbng:netconf">netconf</frontend>
    ${n} =    Netconf Take Event    ems    netconf-confirmed-commit
    Should Contain    ${n}    <session-id>${kid}</session-id>
    Should Contain    ${n}    <confirm-event>start</confirm-event><timeout>2</timeout>
    ${n} =    Netconf Take Event    ems    netconf-config-change    timeout=15
    Should Contain    ${n}    <changed-by><server/><frontend xmlns="urn:v6n:osvbng:netconf">datastore</frontend></changed-by>
    ${n} =    Netconf Take Event    ems    netconf-confirmed-commit
    Should Contain    ${n}    <confirm-event>timeout</confirm-event>
    Should Not Contain    ${n}    <session-id>
    Config Leaf Should Be    ${cp}    ${description}    ${base}
    Netconf Close    key
    Netconf Close    ems

A Periodic Push Carries The Subscribers Tree At Its Cadence
    [Documentation]    NC-59, NC-71, NC-74, NC-77 (rfc8639 2.4.2; rfc8641
    ...    3.7, 4.2; TR-459 R-61, R-62): establish-subscription on
    ...    ds:operational with a subtree filter and a two-second period
    ...    answers with the id, the first push-update carries the ten
    ...    subscribers at once and the next comes one period later;
    ...    netopeer2-cli's establish-push receives the same tree;
    ...    /subscriptions lists both and delete-subscription ends the
    ...    EMS's.
    Connect As Ems
    ${r} =    Netconf Establish    ems    ${subscribers-target}<yp:periodic><yp:period>200</yp:period></yp:periodic>
    Reply Should Be Ok    ${r}    establish-subscription
    ${id} =    Set Variable    ${r}[id]
    Should Be True    int($id) > 0
    ${first} =    Netconf Take Event    ems    push-update
    Should Contain    ${first}    <id>${id}</id>
    ${count} =    Xml Count    ${first}    subscriber
    Should Be Equal As Integers    ${count}    ${sessions}    the push-update carries ${count} subscribers, want ${sessions}
    Should Contain    ${first}    <subscriber-management xmlns="${sm-ns}"><subscribers><subscriber>
    ${second} =    Netconf Take Event    ems    push-update
    ${t1} =    Notification Event Time    ${first}
    ${t2} =    Notification Event Time    ${second}
    ${gap} =    Seconds Between    ${t1}    ${t2}
    Should Be True    1.5 <= $gap <= 3.5    the second push-update came ${gap} s after the first, want the two-second period
    ${handle} =    Start Netopeer2 Subscribed    ${netopeer2}    connect --host ${cp-addr} --port ${port} --login ems-key    establish-push --datastore operational --periodic --period 200    20
    Wait Until Keyword Succeeds    120s    2s    Subscriptions Listed Should Be    ems    2
    ${r} =    Netconf Get    ems    ${subscriptions-filter}
    Should Contain    ${r}[xml]    <subscription><id>${id}</id>
    ${out} =    Wait For Netopeer2 Output    ${handle}
    Should Contain    ${out}    push-update    netopeer2-cli's establish-push got nothing: ${out}
    Should Contain    ${out}    <subscriber>
    ${r} =    Netconf Delete Subscription    ems    ${id}
    Reply Should Be Ok    ${r}    delete-subscription
    Netconf Drain Notifications    ems
    ${n} =    Netconf Take Notification    ems    3
    Should Be Empty    ${n}    a push-update after delete-subscription
    Netconf Close    ems

An On-Change Push Carries One Session's Arrival As A Patch
    [Documentation]    NC-59, NC-77 (rfc8641 3.3, 3.5, 3.7; rfc8072 2): an
    ...    on-change subscription on the subscribers tree without
    ...    sync-on-start sends nothing until a change; the circuit's
    ...    clear action ending the sessions and the blaster's clients
    ...    coming back are push-change-updates whose YANG patch deletes
    ...    and creates subscriber entries by their rfc8040 data resource
    ...    identifier, the created entry carried whole as the value.
    Connect As Ems
    Connect As Key User
    ${r} =    Netconf Establish    ems    ${subscribers-target}<yp:on-change><yp:sync-on-start>false</yp:sync-on-start></yp:on-change>
    Reply Should Be Ok    ${r}    establish-subscription
    ${id} =    Set Variable    ${r}[id]
    ${n} =    Netconf Take Notification    ems    3
    Should Be Empty    ${n}    a record before any change with sync-on-start false: ${n}
    ${r} =    Netconf Rpc    key    <action xmlns="urn:ietf:params:xml:ns:yang:1"><access xmlns="urn:v6n:osvbng:access"><circuits><circuit><id>ac-untagged</id><clear-sessions><message>lab clear for the on-change push</message></clear-sessions></circuit></circuits></access></action>
    Reply Should Be Ok    ${r}    clear-sessions
    ${n} =    Netconf Take Event    ems    push-change-update    timeout=60    must_contain=<operation>delete</operation>
    Should Not Be Empty    ${n}    no push-change-update for the sessions ending
    Should Contain    ${n}    <id>${id}</id><datastore-changes><yang-patch><patch-id>
    Should Contain    ${n}    <target>${subscriber-target}
    Netconf Close    key
    Stop BNG Blaster    ${subscribers}
    Start BNG Blaster In Background    ${subscribers}
    ${n} =    Netconf Take Event    ems    push-change-update    timeout=120    must_contain=<operation>create</operation>
    Should Not Be Empty    ${n}    no push-change-update for a session's arrival
    ${edits} =    Yang Patch Edits    ${n}
    ${created} =    Evaluate    [e for e in $edits if e['operation'] == 'create' and e['target'].startswith('${subscriber-target}')]
    Should Not Be Empty    ${created}    no create edit of a subscriber: ${edits}
    Should Contain    ${created}[0][value]    <subscriber xmlns="${sm-ns}">
    Should Contain    ${created}[0][value]    <id>
    Wait For Sessions Established    ${subscribers}    ${sessions}    timeout=120s
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}
    Netconf Close    ems

Dampening Coalesces A Storm
    [Documentation]    NC-77 (rfc8641 3.3, 4.2): an on-change subscription
    ...    on running with a three-second dampening period sends the
    ...    first change at once, then one record for the two commits
    ...    inside the window carrying the last value and not the
    ...    middle one, and nothing more.
    Connect As Ems
    Connect As Key User
    ${r} =    Netconf Establish    ems    ${system-running}<yp:on-change><yp:dampening-period>300</yp:dampening-period><yp:sync-on-start>false</yp:sync-on-start></yp:on-change>
    Reply Should Be Ok    ${r}    establish-subscription
    Commit Description Over gNMI    damp-1
    ${n} =    Netconf Take Event    ems    push-change-update
    Should Contain    ${n}    >damp-1</description>
    # The window opened with that record. The two commits inside it go
    # over a session that is already open: a gNMI commit here starts a
    # container each time, two of them took 2.0 and 2.9 s on a busy
    # host, and the second landed after the window had closed with
    # damp-2 in its record (osvbng #1004).
    Commit Description Over NETCONF    key    damp-2
    Commit Description Over NETCONF    key    damp-3
    ${n} =    Netconf Take Event    ems    push-change-update    timeout=8
    Should Not Be Empty    ${n}    no record at the end of the dampening period
    Should Contain    ${n}    >damp-3</description>
    Should Not Contain    ${n}    damp-2
    ${more} =    Netconf Take Notification    ems    4
    Should Be Empty    ${more}    a third record for two commits in one window: ${more}
    Netconf Close    key
    Netconf Close    ems

A Second Kind On One Session Is Operation-Not-Supported
    [Documentation]    NC-63 (rfc8640 3): an rfc8639 establish on a session
    ...    with an rfc5277 subscription, and an rfc5277
    ...    create-subscription on a session with an rfc8639 one, are
    ...    operation-not-supported; the ids of /subscriptions are the
    ...    rfc8639 ones alone.
    Connect As Ems
    Connect As Key User
    ${r} =    Netconf Create Subscription    ems
    Reply Should Be Ok    ${r}    create-subscription
    ${r} =    Netconf Establish    ems    <stream>NETCONF</stream>
    Reply Should Be Refused    ${r}    operation-not-supported
    ${r} =    Netconf Establish    key    <stream>NETCONF</stream>
    Reply Should Be Ok    ${r}    establish-subscription
    ${r} =    Netconf Create Subscription    key
    Reply Should Be Refused    ${r}    operation-not-supported
    ${r} =    Netconf Get    key    ${subscriptions-filter}
    ${listed} =    Xml Count    ${r}[xml]    subscription
    Should Be Equal As Integers    ${listed}    1
    Netconf Close    key
    Netconf Close    ems

The Subscription Ends With Its Session
    [Documentation]    NC-63, NC-70 (rfc5277 2.3, 3.5; rfc8640 5): a
    ...    periodic subscription is listed while its session lives and
    ...    gone from /subscriptions once the session closes; the key
    ...    session's own subscription ends when kill-session ends it.
    ${ems} =    Connect As Ems
    ${kid} =    Connect As Key User
    ${r} =    Netconf Establish    ems    ${system-running}<yp:periodic><yp:period>100</yp:period></yp:periodic>
    Reply Should Be Ok    ${r}    establish-subscription
    ${id} =    Set Variable    ${r}[id]
    ${r} =    Netconf Establish    key    ${system-running}<yp:periodic><yp:period>100</yp:period></yp:periodic>
    Reply Should Be Ok    ${r}    establish-subscription
    ${kidsub} =    Set Variable    ${r}[id]
    ${r} =    Netconf Get    key    ${subscriptions-filter}
    Should Contain    ${r}[xml]    <subscription><id>${id}</id>
    Should Contain    ${r}[xml]    <name>session-${ems}</name>
    Netconf Close    ems
    Wait Until Keyword Succeeds    20s    1s    Subscription Should Be Gone    key    ${id}
    Connect As Ems
    ${r} =    Netconf Kill    ems    ${kid}
    Reply Should Be Ok    ${r}    kill-session
    Run Keyword And Ignore Error    Netconf Drop    key
    Wait Until Keyword Succeeds    20s    1s    Subscription Should Be Gone    ems    ${kidsub}
    Netconf Close    ems

A Slow Subscriber Drops A Batch And Not The CP
    [Documentation]    NC-79, OS-35 (rfc8641 3.11.1; the bus rule of ADR
    ...    0016): netopeer2-cli holds a one-second periodic subscription
    ...    to the whole operational datastore and is frozen for about
    ...    ninety seconds (docker pause), so its channel stops draining
    ...    and the CP's writes to it block; the CP keeps committing,
    ...    keeps answering the EMS and keeps sending the EMS its records,
    ...    the frozen subscriber's sent counter stalls at far fewer
    ...    records than the ticks that passed (the skipped batches), and
    ...    when the client disconnects on its thaw the blocked
    ...    subscription ends with its session, nothing leaks and nothing
    ...    panics. netopeer2-cli reads one push-update and stops
    ...    consuming (its cli prints the first notification only), so the
    ...    frozen client's thaw is its disconnect: the hold's frozen
    ...    sleep has expired by then.
    Connect As Ems
    ${handle} =    Start Netopeer2 Subscribed    ${netopeer2}    connect --host ${cp-addr} --port ${port} --login ems-key    establish-push --datastore operational --periodic --period 100    60
    Wait Until Keyword Succeeds    120s    2s    Subscriptions Listed Should Be    ems    1
    ${started} =    Get Time    epoch
    Run Process    docker    pause    ${netopeer2}
    ${r} =    Netconf Create Subscription    ems
    Reply Should Be Ok    ${r}    create-subscription
    Sleep    60s    the frozen subscriber's channel fills
    ${before} =    Netopeer2 Sent Records    ems
    Commit Description Over gNMI    slow-1
    ${n} =    Netconf Take Event    ems    netconf-config-change
    Should Not Be Empty    ${n}    the EMS got no record while another subscriber is frozen
    Config Leaf Should Be    ${cp}    ${description}    slow-1
    Sleep    15s    the 15 s the frozen subscriber's records are counted over
    ${after} =    Netopeer2 Sent Records    ems
    Should Be True    ${after} - ${before} < 10    the frozen subscriber was still being fed ${before} to ${after} records in 15 s
    ${elapsed} =    Evaluate    int(time.time()) - int($started)    modules=time
    Should Be True    ${after} < ${elapsed} - 20    the frozen subscriber was sent ${after} records in ${elapsed} s: no batch was skipped
    Run Process    docker    unpause    ${netopeer2}
    ${out} =    Wait For Netopeer2 Output    ${handle}    timeout=240s
    Should Contain    ${out}    <push-update    netopeer2-cli's establish-push got nothing: ${out}
    Wait Until Keyword Succeeds    60s    2s    Subscriptions Listed Should Be    ems    0
    Log Line Present    ${cp}    "msg":"netconf notification"    "event":"netconf-config-change"
    ${rc}    ${panics} =    Run And Return Rc And Output    docker logs ${cp} 2>&1 | grep -c panic
    Should Be Equal As Strings    ${panics}    0    the CP logged a panic
    Netconf Close    ems

A CP Restart Ends Every Subscription And The EMS Re-Subscribes
    [Documentation]    Rule 10 (ADR 0061 consequences; rfc5277 3.5;
    ...    rfc8640 5): the subscriptions are the instance's memory; a CP
    ...    killed under a live periodic subscription comes back with
    ...    none, the EMS reconnects, finds /subscriptions empty,
    ...    establishes again and is pushed to; the UP re-associates.
    Connect As Ems
    ${r} =    Netconf Establish    ems    ${system-running}<yp:periodic><yp:period>100</yp:period></yp:periodic>
    Reply Should Be Ok    ${r}    establish-subscription
    Netconf Take Event    ems    push-update
    ${serving} =    Count Log Lines    ${cp}    "msg":"osvbng-cp serving"
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Run Process    docker    kill    -s    KILL    ${cp}
    Run Process    docker    start    ${cp}
    Wait For New Log Line    ${cp}    "msg":"osvbng-cp serving"    ${serving}    timeout=120s
    Run Keyword And Ignore Error    Netconf Drop    ems
    Wait Until Keyword Succeeds    60s    2s    Connect As Ems
    ${r} =    Netconf Get    ems    ${subscriptions-filter}
    Reply Should Be Ok    ${r}    get of the subscriptions
    Should Not Contain    ${r}[xml]    <subscription>    a subscription survived the restart
    ${r} =    Netconf Establish    ems    ${system-running}<yp:periodic><yp:period>100</yp:period></yp:periodic>
    Reply Should Be Ok    ${r}    establish-subscription after the restart
    ${n} =    Netconf Take Event    ems    push-update
    Should Contain    ${n}    <system xmlns="${system-ns}">
    Netconf Close    ems
    Wait For UP Attached    ${up1}    timeout=120s
    Wait For New Audit Clean    ${cp}    ${audits}

*** Keywords ***
Deploy Publication Lab
    # The host key in the standing CP is the one lab-ssh.sh wrote for
    # it; a kept run reads it back instead of making a new one.
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}
        ${key} =    Hostkey B64    ${ssh}/host_key.pub
        Set Suite Variable    ${hostkey}    ${key}
        RETURN
    END
    Reset Coverage    ${cover-nodes}
    ${result} =    Run Process    ${CURDIR}/../lib/lab-ssh.sh    ${ssh}    ${cp-addr}    ems-key
    Should Be Equal As Integers    ${result.rc}    0    ssh material: ${result.stdout} ${result.stderr}
    ${key} =    Hostkey B64    ${ssh}/host_key.pub
    Set Suite Variable    ${hostkey}    ${key}
    Deploy Topology    ${lab-file}
    Wait For Log Line    ${cp}    "msg":"netconf serving","listen":"[::]:830"

Destroy Publication Lab
    Run Keyword And Ignore Error    Run Process    docker    unpause    ${netopeer2}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    35-netconf-notifications    ${cover-nodes}

Connect As Ems
    [Documentation]    The password user's session under the alias ems;
    ...    returns its session-id.
    ${id} =    Netconf Connect    ems    ${cp-addr}    ${port}    ems    password=ems-password    hostkey_b64=${hostkey}
    RETURN    ${id}

Connect As Key User
    [Documentation]    The key user's session under the alias key.
    ${id} =    Netconf Connect    key    ${cp-addr}    ${port}    ems-key    key_filename=${ssh}/client_key    hostkey_b64=${hostkey}
    RETURN    ${id}

Config Leaf
    [Documentation]    One configuration leaf over gNMI (type config), as
    ...    the oracle beside NETCONF.
    [Arguments]    ${cp}    ${path}
    ${out} =    Get State    ${cp}    ${path}    config
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${value}

Config Leaf Should Be
    [Arguments]    ${cp}    ${path}    ${expected}
    ${value} =    Config Leaf    ${cp}    ${path}
    Should Be Equal As Strings    ${value}    ${expected}    ${path} reads ${value}, want ${expected}

Commit Description Over NETCONF
    [Documentation]    One commit of the system description from a
    ...    session that is already open: an edit of the candidate and
    ...    its commit, milliseconds apart.
    [Arguments]    ${alias}    ${text}
    ${r} =    Netconf Edit Config    ${alias}    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>%s</description></config></system>' % $text }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ${alias}
    Reply Should Be Ok    ${r}    commit

Commit Description Over gNMI
    [Documentation]    One gNMI commit, the whole document with the
    ...    system description set to the text, the way a controller's
    ...    Set lands (a non-NETCONF session to rfc6470).
    [Arguments]    ${text}
    ${doc} =    Get File    ${CURDIR}/config/cp/config.json
    ${doc} =    Replace String    ${doc}    "description": "base"    "description": "${text}"
    ${file} =    Set Variable    ${OUTPUT_DIR}/cp-${text}.json
    Create File    ${file}    ${doc}
    Configure CP Should Succeed    ${cp}    ${file}

Subscriptions Listed Should Be
    [Documentation]    The number of entries /subscriptions holds.
    [Arguments]    ${alias}    ${expected}
    ${r} =    Netconf Get    ${alias}    ${subscriptions-filter}
    Reply Should Be Ok    ${r}    get of the subscriptions
    ${listed} =    Xml Count    ${r}[xml]    subscription
    Should Be Equal As Integers    ${listed}    ${expected}    the subscriptions list holds ${listed}, want ${expected}: ${r}[xml]

Subscription Should Be Gone
    [Arguments]    ${alias}    ${id}
    ${r} =    Netconf Get    ${alias}    ${subscriptions-filter}
    Reply Should Be Ok    ${r}    get of the subscriptions
    Should Not Contain    ${r}[xml]    <subscription><id>${id}</id>

Netopeer2 Sent Records
    [Documentation]    The sent-event-records of the one subscription
    ...    /subscriptions lists that is not the EMS's (netopeer2-cli's),
    ...    read over the EMS session.
    [Arguments]    ${alias}
    ${r} =    Netconf Get    ${alias}    ${subscriptions-filter}
    Reply Should Be Ok    ${r}    get of the subscriptions
    ${sent} =    Xml Texts    ${r}[xml]    sent-event-records
    Length Should Be    ${sent}    1    one subscription listed, netopeer2-cli's: ${r}[xml]
    RETURN    ${{ int($sent[0]) }}
