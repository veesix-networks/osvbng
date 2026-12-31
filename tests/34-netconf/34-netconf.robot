# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The NETCONF frontend's suite (vbng #443; ADR 0061; research/netconf.md
"Exit"; design/cp-config-and-reconcile.md "The NETCONF frontend"): an
EMS, played by ncclient, configures and reads a CP over SSH on port 830
while ten of bngblaster's dual-stack IPoE subscribers are online on the
UP. The hello and chunked framing are proven against a second
implementation (netopeer2-cli), a password user and a key user log in
and the refusals are on the audit line without the secret, a shell on
the NETCONF port is refused, get-config of running is the gNMI tree,
a subtree filter selects one circuit, get carries the subscribers'
state, the EMS flow (lock, edit-config, validate, commit, unlock)
creates a circuit the UP programs, an edit-config on running is one
generation, a second session is refused the lock and so is a gNMI Set,
discard leaves running alone, a stale candidate is refused and kept,
the confirmed commit reverts on its timeout, stays when confirmed, is
confirmed and cancelled through its persist-id from other sessions and
reverts when its session closes, a disruptive commit needs its
acknowledgement, get-schema returns modules a parser loads, netconf-
state lists the session and its lock, the clear action ends the
subscribers' sessions, every operation is on the audit line, and a CP
restart under an open session drops the lock, the candidate and the
unconfirmed commit (rule 10).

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

Suite Setup         Deploy NETCONF Lab
Suite Teardown      Destroy NETCONF Lab
Test Teardown       Netconf Close All

*** Variables ***
${lab-name}         osvbng-netconf
${lab-file}         ${CURDIR}/34-netconf.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${netopeer2}        clab-${lab-name}-netopeer2
${cover-nodes}      cp up1
${ssh}              ${CURDIR}/config/ssh
${cp-addr}          172.31.100.10
${port}             830
${sessions}         10
${access-ns}        urn:v6n:osvbng:access
${system-ns}        urn:v6n:osvbng:system
${sm-ns}            urn:v6n:osvbng:subscriber-management
${ncm-ns}           urn:ietf:params:xml:ns:yang:ietf-netconf-monitoring
${yang-ns}          urn:ietf:params:xml:ns:yang:1
${access-filter}    <access xmlns="${access-ns}"/>
${system-filter}    <system xmlns="${system-ns}"/>
${description}      /system/config/description
# A tagged circuit on the access port beside the untagged one, the shape
# tests/27 configures over the CLI. The two profile leaves are augments
# from the subscriber-management and ipoe modules and sit in their
# namespaces (rfc7950 7.1.3).
${circuit}          <access xmlns="${access-ns}"><circuits><circuit><id>ac-tagged</id><config><id>ac-tagged</id><punt-protocol>DHCPV4</punt-protocol><punt-protocol>DHCPV6</punt-protocol><unnumbered-interface>ci-lo0</unnumbered-interface><subscriber-profile xmlns="${sm-ns}">homes</subscriber-profile><ipoe-profile xmlns="urn:v6n:osvbng:ipoe">dhcp-std</ipoe-profile></config><handover><config><parent-type>PORT</parent-type><port>access0</port></config><tags><tag><position>1</position><config><position>1</position><vid>100</vid><tpid>DOT1Q</tpid></config></tag></tags></handover></circuit></circuits></access>
# A local user with a password, the one osvbng:sensitive leaf this lab can
# set without touching an admission: the policy is ACCEPT_ALL and reads
# no user.
${user-secret}      s3cret-of-line-541
${local-user}       <subscriber-management xmlns="${sm-ns}"><aaa xmlns="urn:v6n:osvbng:aaa"><users><user><username>line-541</username><config><username>line-541</username><password>${user-secret}</password></config></user></users></aaa></subscriber-management>
${retag}            <access xmlns="${access-ns}"><circuits><circuit><id>ac-tagged</id><handover><tags><tag><position>1</position><config><vid>101</vid></config></tag></tags></handover></circuit></circuits></access>

*** Test Cases ***
UP Attaches And Configuration Commits
    [Documentation]    The lab's base: the UP attached, the 28 document
    ...    committed over gNMI, the circuits converged, ten subscribers
    ...    online so the get and action cases have state to show.
    Wait For UP Attached    ${up1}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Audit Clean    ${cp}    up-lab-1
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}    timeout=120s
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}

The Hello Advertises The Capabilities And The Modules
    [Documentation]    NC-2, NC-24, NC-42, NC-46: ncclient's view of the
    ...    hello carries base 1.0 and 1.1, the capabilities of ADR 0061
    ...    point 10 and every osvbng module with its revision, and not
    ...    startup, url or xpath; netopeer2-cli, a second implementation
    ...    over libnetconf2, connects by key, is given a session-id,
    ...    sees the same capabilities and reads running through chunked
    ...    framing (it speaks base:1.1 alone).
    ${id} =    Connect As Ems
    Should Be True    ${id} > 0
    ${caps} =    Netconf Capabilities    ems
    FOR    ${want}    IN    urn:ietf:params:netconf:base:1.0    urn:ietf:params:netconf:base:1.1
    ...    urn:ietf:params:netconf:capability:writable-running:1.0    urn:ietf:params:netconf:capability:candidate:1.0
    ...    urn:ietf:params:netconf:capability:confirmed-commit:1.1    urn:ietf:params:netconf:capability:rollback-on-error:1.0
    ...    urn:ietf:params:netconf:capability:validate:1.1    urn:ietf:params:netconf:capability:with-defaults:1.0?basic-mode=explicit&also-supported=report-all
    ...    urn:v6n:osvbng:netconf:capability:commit-options:1.0    ${ncm-ns}?module=ietf-netconf-monitoring&revision=2010-10-04&deviations=osvbng-netconf
        List Should Contain Value    ${caps}    ${want}    the hello lacks ${want}
    END
    ${modules} =    Evaluate    [c for c in $caps if c.startswith('urn:v6n:osvbng:access?module=osvbng-access&revision=')]
    Length Should Be    ${modules}    1    osvbng-access is not advertised with its revision: ${caps}
    ${library} =    Evaluate    [c for c in $caps if c.startswith('urn:ietf:params:netconf:capability:yang-library:1.0?revision=2019-01-04&module-set-id=')]
    Length Should Be    ${library}    1    ${caps}
    FOR    ${absent}    IN    :startup:    :url:    :xpath:
        ${hits} =    Evaluate    [c for c in $caps if $absent in c]
        Should Be Empty    ${hits}    the hello advertises ${absent}
    END
    # Publication (vbng #448, tests/35) added the two of rfc5277.
    List Should Contain Value    ${caps}    urn:ietf:params:netconf:capability:notification:1.0
    List Should Contain Value    ${caps}    urn:ietf:params:netconf:capability:interleave:1.0
    ${out} =    Netopeer2 Script    ${netopeer2}    connect --host ${cp-addr} --port ${port} --login ems-key\nstatus\nget-config --source running
    Should Match Regexp    ${out}    ID\\s*:\\s*\\d+    netopeer2-cli got no session-id: ${out}
    Should Contain    ${out}    urn:ietf:params:netconf:base:1.1
    Should Contain    ${out}    urn:v6n:osvbng:netconf:capability:commit-options:1.0
    Should Contain    ${out}    <user-planes xmlns="urn:v6n:osvbng:user-planes">
    Should Contain    ${out}    <id>ac-untagged</id>
    Netconf Close    ems

A Password User And A Key User Log In And A Wrong Password Is Refused
    [Documentation]    NC-4, NC-40, NC-45: the password user from the
    ...    gNMI credentials file and the key user from the authorized
    ...    keys directory each open a session; a wrong password, an
    ...    unknown user and a key the user's file lacks are refused
    ...    before the hello; every outcome is on the audit line with the
    ...    username and never the password.
    Connect As Ems
    Connect As Key User
    ${r} =    Netconf Get Config    key    running    ${system-filter}
    Reply Should Be Ok    ${r}    the key user's get-config
    Netconf Close    key
    Netconf Close    ems
    ${before} =    Count Log Lines    ${cp}    "msg":"netconf refused"
    Netconf Connect Should Fail    ${cp-addr}    ${port}    ems    password=wr0ng-password    hostkey_b64=${hostkey}
    Netconf Connect Should Fail    ${cp-addr}    ${port}    nobody    password=ems-password    hostkey_b64=${hostkey}
    Netconf Connect Should Fail    ${cp-addr}    ${port}    ems    key_filename=${ssh}/client_key    hostkey_b64=${hostkey}
    Wait Until Keyword Succeeds    10s    1s    Log Count Exceeds    ${cp}    "msg":"netconf refused"    ${${before} + 2}
    Log Line Present    ${cp}    "msg":"netconf refused"    "username":"nobody"
    Log Line Present    ${cp}    "msg":"netconf authenticated","username":"ems-key","method":"publickey"
    ${leaked} =    Count Log Lines    ${cp}    -password
    Should Be Equal As Integers    ${leaked}    0    a password reached the CP's log

A Shell Request Is Refused On The NETCONF Port
    [Documentation]    rfc6242 3 (NC-5, NC-41): the port serves the
    ...    netconf subsystem alone; an exec request from ssh is refused
    ...    on the channel and logged.
    ${before} =    Count Log Lines    ${cp}    "msg":"netconf channel request refused"
    ${result} =    Run Process    ssh    -p    ${port}    -i    ${ssh}/client_key    -o    UserKnownHostsFile\=${ssh}/known_hosts    -o    StrictHostKeyChecking\=yes    -o    BatchMode\=yes    ems-key@${cp-addr}    true    stderr=STDOUT    timeout=30s
    Should Not Be Equal As Integers    ${result.rc}    0    ssh ran a command on the NETCONF port: ${result.stdout}
    Wait Until Keyword Succeeds    10s    1s    Log Count Exceeds    ${cp}    "msg":"netconf channel request refused"    ${before}
    Log Line Present    ${cp}    "msg":"netconf channel request refused"    "request":"exec"

Get-Config Of Running Equals The gNMI Tree
    [Documentation]    NC-12, NC-50 (R-59): the access tree of one
    ...    generation over get-config in XML and over gNMI in JSON_IETF
    ...    reduce to the same leaves with the same values. gNMI reports
    ...    the defaults in use (CFG-13), so the get-config asks for
    ...    report-all (rfc6243 3.1) to compare like with like.
    Connect As Ems
    ${r} =    Netconf Get Config    ems    running    ${access-filter}    with_defaults=report-all
    Reply Should Be Ok    ${r}    get-config
    ${xml} =    Xml Leaves    ${r}[xml]    access
    ${out} =    Get State    ${cp}    /access    config
    ${json} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    ${gnmi} =    Json Leaves    ${json}
    Should Be Equal    ${xml}    ${gnmi}    the XML and the JSON of generation 1 differ
    Should Contain    ${xml}    id=ac-untagged
    Netconf Close    ems

A Subtree Filter Selects One Circuit
    [Documentation]    NC-38 (rfc6241 6.4.5): a content match on the
    ...    circuit's id returns that entry whole and no other node.
    Connect As Ems
    ${r} =    Netconf Get Config    ems    running    <access xmlns="${access-ns}"><circuits><circuit><id>ac-untagged</id></circuit></circuits></access>
    Reply Should Be Ok    ${r}    get-config
    ${circuits} =    Xml Count    ${r}[xml]    circuit
    Should Be Equal As Integers    ${circuits}    1
    ${groups} =    Xml Count    ${r}[xml]    resilience-group
    Should Be Equal As Integers    ${groups}    0    the filter let the groups through
    ${pools} =    Xml Count    ${r}[xml]    ipv4-pool
    Should Be Equal As Integers    ${pools}    0    the filter let another module through
    ${iface} =    Xml Text    ${r}[xml]    unnumbered-interface
    Should Be Equal    ${iface}    ci-lo0
    Netconf Close    ems

Get Returns The Subscribers With Their State
    [Documentation]    NC-12, NC-57 (R-59, OS-3): the ten sessions are
    ...    in <get> with their state leaves and absent from <get-config>
    ...    (config false, rfc6241 1.4).
    Connect As Ems
    ${r} =    Netconf Get    ems    <subscriber-management xmlns="${sm-ns}"><subscribers/></subscriber-management>
    Reply Should Be Ok    ${r}    get
    ${count} =    Xml Count    ${r}[xml]    subscriber
    Should Be Equal As Integers    ${count}    ${sessions}
    ${statuses} =    Xml Texts    ${r}[xml]    status
    ${established} =    Evaluate    [s for s in $statuses if s == 'ESTABLISHED']
    Length Should Be    ${established}    ${sessions}    ${statuses}
    ${addresses} =    Xml Texts    ${r}[xml]    ipv4-address
    Should Be True    len([a for a in $addresses if a.startswith('10.1.')]) >= ${sessions}    ${addresses}
    ${r} =    Netconf Get Config    ems    running    <subscriber-management xmlns="${sm-ns}"><subscribers/></subscriber-management>
    Reply Should Be Ok    ${r}    get-config
    ${count} =    Xml Count    ${r}[xml]    subscriber
    Should Be Equal As Integers    ${count}    0    get-config carried state
    Netconf Close    ems

Lock, Edit-Config, Validate, Commit And Unlock Create A Circuit The UP Programs
    [Documentation]    NC-20, NC-25, NC-26, NC-33, NC-56 (R-57, R-76):
    ...    the EMS flow against the private candidate; the circuit
    ...    reaches running under the EMS's username through frontend
    ...    netconf, the UP programs its sub-interface and the audit
    ...    converges.
    Connect As Ems
    ${r} =    Netconf Lock    ems    running
    Reply Should Be Ok    ${r}    lock
    ${r} =    Netconf Edit Config    ems    candidate    ${circuit}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Validate    ems    candidate
    Reply Should Be Ok    ${r}    validate
    ${r} =    Netconf Commit    ems    message=ac-tagged from the ems
    Reply Should Be Ok    ${r}    commit
    ${r} =    Netconf Unlock    ems    running
    Reply Should Be Ok    ${r}    unlock
    ${id} =    Running Leaf Over Netconf    ems    <access xmlns="${access-ns}"><circuits><circuit><id>ac-tagged</id></circuit></circuits></access>    id
    Should Be Equal    ${id}    ac-tagged
    Log Line Present    ${cp}    "msg":"committed","principal":"ems","frontend":"netconf"    "message":"ac-tagged from the ems"
    Wait For Audit Clean    ${cp}    up-lab-1
    Circuit Should Exist In VPP    ${up1}
    Netconf Close    ems

Edit-Config On Running Is One Generation
    [Documentation]    NC-34 (ADR 0061 point 4): an edit-config whose
    ...    target is running is one transaction, one generation, read
    ...    back over gNMI; a second edit is the next generation.
    Connect As Ems
    ${before} =    Component Applied Generation    ${cp}    system
    ${r} =    Netconf Edit Config    ems    running    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>direct from netconf</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config running
    Wait For State Leaf    ${cp}    /system/components/component[name=system]/state/applied-generation    ${${before} + 1}
    ${value} =    Config Leaf    ${cp}    ${description}
    Should Be Equal    ${value}    direct from netconf
    ${r} =    Netconf Edit Config    ems    running    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>second</description></config></system>' }}
    Reply Should Be Ok    ${r}    second edit
    Wait For State Leaf    ${cp}    /system/components/component[name=system]/state/applied-generation    ${${before} + 2}
    Netconf Close    ems

A Secret Is Read As Stored Over NETCONF And gNMI And Is On No Log Line
    [Documentation]    ADR 0061's amendment of 2026-12-02 (vbng #541): a
    ...    principal that may write the configuration reads a
    ...    osvbng:sensitive leaf as stored, on both frontends, so what an
    ...    EMS reads it can write back; the secret is written to no log
    ...    line, the commit's audit line included.
    Connect As Ems
    ${r} =    Netconf Edit Config    ems    running    ${local-user}
    Reply Should Be Ok    ${r}    edit-config running
    ${password} =    Running Leaf Over Netconf    ems    <subscriber-management xmlns="${sm-ns}"><aaa xmlns="urn:v6n:osvbng:aaa"><users/></aaa></subscriber-management>    password
    Should Be Equal    ${password}    ${user-secret}    get-config returned ${password}
    Config Leaf Should Be    ${cp}    /subscriber-management/aaa/users/user[username=line-541]/config/password    ${user-secret}
    ${leaked} =    Count Log Lines    ${cp}    ${user-secret}
    Should Be Equal As Integers    ${leaked}    0    the secret reached the log
    Netconf Close    ems

A Second Session Is Refused The Lock And Its gNMI Set Is Refused Too
    [Documentation]    NC-20, NC-21 (rfc6241 7.5; ADR 0061 point 3): the
    ...    lock is denied naming the holder's session-id, the holder's
    ...    own running edit passes, a gNMI Set is refused while the lock
    ...    is held and accepted once it is released.
    ${holder} =    Connect As Ems
    Connect As Key User
    ${r} =    Netconf Lock    ems    running
    Reply Should Be Ok    ${r}    lock
    ${r} =    Netconf Lock    key    running
    ${err} =    Reply Should Be Refused    ${r}    lock-denied
    Should Contain    ${err}[info]    <session-id>${holder}</session-id>
    ${r} =    Netconf Edit Config    key    running    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>intruder</description></config></system>' }}
    Reply Should Be Refused    ${r}    in-use
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/config.json
    Should Not Be Equal As Integers    ${rc}    0    a gNMI Set committed under the NETCONF lock
    Should Contain    ${out}    locked by netconf/${holder}
    ${r} =    Netconf Edit Config    ems    running    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>holder</description></config></system>' }}
    Reply Should Be Ok    ${r}    the holder's edit
    ${r} =    Netconf Unlock    ems    running
    Reply Should Be Ok    ${r}    unlock
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Netconf Close    key
    Netconf Close    ems

Discard-Changes Leaves Running Unchanged
    [Documentation]    NC-25 (rfc6241 8.3.4.2): an edited candidate is
    ...    reset to running by discard-changes and nothing was committed.
    Connect As Ems
    ${before} =    Config Leaf    ${cp}    ${description}
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>discarded</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Get Config    ems    candidate    ${system-filter}
    Should Contain    ${r}[xml]    <description>discarded</description>
    ${r} =    Netconf Discard    ems
    Reply Should Be Ok    ${r}    discard-changes
    ${r} =    Netconf Get Config    ems    candidate    ${system-filter}
    Should Not Contain    ${r}[xml]    discarded
    ${after} =    Config Leaf    ${cp}    ${description}
    Should Be Equal    ${before}    ${after}
    Netconf Close    ems

A Stale Candidate Is Refused At Commit And Kept
    [Documentation]    GL-16 over NETCONF (ADR 0061 point 2): the key
    ...    user's candidate was opened before the password user's
    ...    commit; its commit is operation-failed with candidate-stale,
    ...    its content is kept for inspection, and discard-changes then
    ...    re-opens it on the new running.
    Connect As Ems
    Connect As Key User
    ${r} =    Netconf Edit Config    key    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>stale</description></config></system>' }}
    Reply Should Be Ok    ${r}    the key user's edit
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>fresh</description></config></system>' }}
    Reply Should Be Ok    ${r}    the password user's edit
    ${r} =    Netconf Commit    ems
    Reply Should Be Ok    ${r}    the password user's commit
    ${r} =    Netconf Commit    key
    Reply Should Be Refused    ${r}    operation-failed    candidate-stale
    ${r} =    Netconf Get Config    key    candidate    ${system-filter}
    Should Contain    ${r}[xml]    <description>stale</description>    the stale candidate was discarded
    ${r} =    Netconf Discard    key
    Reply Should Be Ok    ${r}    discard-changes
    ${r} =    Netconf Get Config    key    candidate    ${system-filter}
    Should Contain    ${r}[xml]    <description>fresh</description>
    Netconf Close    key
    Netconf Close    ems

A Confirmed Commit Reverts On Timeout And Is Kept When Confirmed
    [Documentation]    NC-28 (rfc6241 8.4.1): a confirmed commit with a
    ...    two second timeout is running until the timer reverts it; a
    ...    confirming commit within the timeout keeps the next one.
    Connect As Ems
    ${base} =    Config Leaf    ${cp}    ${description}
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>reverts</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems    confirmed=${True}    timeout=2
    Reply Should Be Ok    ${r}    confirmed commit
    # Read over the session already open, a tenth of a second: the gNMI
    # oracle is a container run, which took 3.09 s on a busy node in
    # the 1.2.3 cycle and so read the leaf a second after the timer had
    # rightly reverted it (committed 02:19:43.524, reverted 45.525).
    ${r} =    Netconf Get Config    ems    running    ${system-filter}
    Should Contain    ${r}[xml]    <description>reverts</description>    the confirmed commit is not running
    Wait Until Keyword Succeeds    20s    1s    Config Leaf Should Be    ${cp}    ${description}    ${base}
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>confirmed</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems    confirmed=${True}    timeout=30
    Reply Should Be Ok    ${r}    confirmed commit
    ${r} =    Netconf Commit    ems
    Reply Should Be Ok    ${r}    confirming commit
    Sleep    3s    three seconds in which the confirmed change must stay
    Config Leaf Should Be    ${cp}    ${description}    confirmed
    Netconf Close    ems

A Confirmed Commit With Persist Is Confirmed From Another Session And Cancelled From A Third
    [Documentation]    NC-29, NC-31 (rfc6241 8.4.1, 8.4.4.1): with
    ...    persist the confirming commit comes from the key user's
    ...    session with the persist-id and a wrong one is invalid-value;
    ...    a second persisted commit is cancelled from a third session.
    Connect As Ems
    Connect As Key User
    Netconf Connect    third    ${cp-addr}    ${port}    ems    password=ems-password    hostkey_b64=${hostkey}
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>persisted</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems    confirmed=${True}    timeout=60    persist=lab-token
    Reply Should Be Ok    ${r}    persisted commit
    ${r} =    Netconf Commit    key    persist_id=wrong-token
    Reply Should Be Refused    ${r}    invalid-value
    ${r} =    Netconf Commit    key    persist_id=lab-token
    Reply Should Be Ok    ${r}    confirming commit by persist-id
    Config Leaf Should Be    ${cp}    ${description}    persisted
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>cancelled</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems    confirmed=${True}    timeout=60    persist=lab-token-2
    Reply Should Be Ok    ${r}    second persisted commit
    Config Leaf Should Be    ${cp}    ${description}    cancelled
    ${r} =    Netconf Cancel Commit    third    persist_id=lab-token-2
    Reply Should Be Ok    ${r}    cancel-commit by persist-id
    Config Leaf Should Be    ${cp}    ${description}    persisted
    Netconf Close    third
    Netconf Close    key
    Netconf Close    ems

A Confirmed Commit Reverts When Its Session Closes
    [Documentation]    NC-30 (rfc6241 8.4.1): without persist, the
    ...    issuing session's close before the timeout restores the
    ...    configuration, and the CP says so on its audit line.
    Connect As Ems
    ${base} =    Config Leaf    ${cp}    ${description}
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>orphaned</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems    confirmed=${True}    timeout=600
    Reply Should Be Ok    ${r}    confirmed commit
    Config Leaf Should Be    ${cp}    ${description}    orphaned
    Netconf Close    ems
    Wait Until Keyword Succeeds    20s    1s    Config Leaf Should Be    ${cp}    ${description}    ${base}
    Log Line Present    ${cp}    confirmed commit pending, reverted

A Disruptive Commit Needs Its Acknowledgement
    [Documentation]    ADR 0061 point 6 (ADR 0022, CFG-45): the tagged
    ...    circuit's vid change is entity-disruptive; the commit is
    ...    operation-failed with impact-unacknowledged naming the
    ...    circuit, and passes with acknowledge-impact.
    Connect As Ems
    ${r} =    Netconf Edit Config    ems    candidate    ${retag}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems
    ${err} =    Reply Should Be Refused    ${r}    operation-failed    impact-unacknowledged
    Should Contain    ${err}[info]    ac-tagged
    ${r} =    Netconf Commit    ems    acknowledge=entity-disruptive    message=move the circuit
    Reply Should Be Ok    ${r}    acknowledged commit
    ${vid} =    Config Leaf    ${cp}    /access/circuits/circuit[id=ac-tagged]/handover/tags/tag[position=1]/config/vid
    Should Be Equal As Integers    ${vid}    101
    Netconf Close    ems

Get-Schema Returns The Module An EMS Can Load
    [Documentation]    NC-49 (rfc6022 3.1): every module the hello
    ...    advertises is fetched by get-schema and the set loads in a
    ...    YANG parser (the CP image's yangtree over the files), with
    ...    the access module's tree in the output; an unknown module is
    ...    invalid-value.
    Connect As Ems
    ${dir} =    Set Variable    ${ssh}/schemas
    Create Directory    ${dir}
    ${caps} =    Netconf Capabilities    ems
    ${names} =    Evaluate    [c.split('module=')[1].split('&')[0] for c in $caps if 'module=' in c] + ['ietf-yang-library']
    FOR    ${name}    IN    @{names}
        ${r} =    Netconf Get Schema    ems    ${name}
        Reply Should Be Ok    ${r}    get-schema ${name}
        Should Contain    ${r}[text]    module ${name} {
        Create File    ${dir}/${name}.yang    ${r}[text]
    END
    ${result} =    Run Process    docker    run    --rm    --entrypoint    /usr/bin/yangtree    -v    ${dir}:/schemas:ro    osvbng-dev:latest    -dir    /schemas    -model    osvbng-access    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    yangtree did not load the fetched modules: ${result.stdout}
    Should Contain    ${result.stdout}    +--rw circuits
    ${r} =    Netconf Get Schema    ems    nope
    Reply Should Be Refused    ${r}    invalid-value
    Netconf Close    ems

Netconf-State Lists The Session And Its Lock
    [Documentation]    NC-48 (rfc6022 2.1): the sessions list carries
    ...    this session with its username and transport, the running
    ...    datastore its lock with the holder's session-id, the schemas
    ...    the access module, the statistics the sessions started.
    ${id} =    Connect As Ems
    ${r} =    Netconf Lock    ems    running
    Reply Should Be Ok    ${r}    lock
    ${r} =    Netconf Get    ems    <netconf-state xmlns="${ncm-ns}"/>
    Reply Should Be Ok    ${r}    get
    Should Contain    ${r}[xml]    <session-id>${id}</session-id>
    Should Contain    ${r}[xml]    <username>ems</username>
    Should Contain    ${r}[xml]    <transport>netconf-ssh</transport>
    Should Contain    ${r}[xml]    <locked-by-session>${id}</locked-by-session>
    Should Contain    ${r}[xml]    <identifier>osvbng-access</identifier>
    ${started} =    Xml Text    ${r}[xml]    in-sessions
    Should Be True    ${started} >= 12    ${started} sessions started
    ${r} =    Netconf Unlock    ems    running
    Reply Should Be Ok    ${r}    unlock
    ${r} =    Netconf Get    ems    <netconf-state xmlns="${ncm-ns}"><datastores/></netconf-state>
    Should Not Contain    ${r}[xml]    locked-by-session
    Netconf Close    ems

A Clear Action Over NETCONF Ends The Session
    [Documentation]    NC-52 (rfc7950 7.15.2; ADR 0044 point 8): the
    ...    circuit's clear-sessions action through <action> ends the
    ...    ten subscribers: the reply carries the count, the sessions
    ...    leave the UP and the subscribers tree (the blaster's DHCP
    ...    clients learn of it at their renewal, as on gNMI); an action
    ...    on a circuit running lacks is data-missing.
    Connect As Ems
    ${r} =    Netconf Rpc    ems    <action xmlns="${yang-ns}"><access xmlns="${access-ns}"><circuits><circuit><id>ac-untagged</id><clear-sessions><message>lab clear over netconf</message></clear-sessions></circuit></circuits></access></action>
    Reply Should Be Ok    ${r}    action
    ${ended} =    Xml Text    ${r}[xml]    sessions-ended
    Should Be Equal As Integers    ${ended}    ${sessions}
    Wait For Log Line    ${cp}    "msg":"action","principal":"ems","frontend":"netconf"    10s
    Wait For Log Line    ${cp}    "msg":"circuit cleared by the operator"    10s    "circuit":"ac-untagged"
    Wait For Sessions Gone From VPP    ${up1}    prefix=10.1.
    ${r} =    Netconf Rpc    ems    <action xmlns="${yang-ns}"><access xmlns="${access-ns}"><circuits><circuit><id>ac-missing</id><clear-sessions/></circuit></circuits></access></action>
    Reply Should Be Refused    ${r}    data-missing
    Netconf Close    ems

Every Operation Is On The Audit Line Without The Secret
    [Documentation]    GL-22 for NETCONF: session starts and ends,
    ...    locks, commits, refusals, actions and a kill-session are each
    ...    on the CP's audit line with the session-id and the username;
    ...    no credential is.
    ${victim} =    Connect As Key User
    Connect As Ems
    ${r} =    Netconf Kill    ems    ${victim}
    Reply Should Be Ok    ${r}    kill-session
    Wait For Log Line    ${cp}    "msg":"netconf kill-session"    10s    "killed":${victim}
    Netconf Close    ems
    FOR    ${line}    IN    "msg":"netconf session started","session_id":    "msg":"netconf session ended","session_id":    "msg":"netconf lock","session_id":
    ...    "msg":"netconf unlock","session_id":    "msg":"committed","principal":"ems","frontend":"netconf"    "msg":"commit refused","principal":"ems-key","frontend":"netconf"
    ...    "msg":"netconf refused"    "msg":"action","principal":"ems","frontend":"netconf"    "msg":"netconf cancel-commit"
        ${count} =    Count Log Lines    ${cp}    ${line}
        Should Be True    ${count} > 0    no audit line ${line}
    END
    ${leaked} =    Count Log Lines    ${cp}    -password
    Should Be Equal As Integers    ${leaked}    0    a credential reached the log

A CP Restart Under An Open Session Drops The Lock, The Candidate And The Unconfirmed Commit
    [Documentation]    Rule 10 (ADR 0061 consequences; rfc6241 2.1,
    ...    8.4.1; CFG-40): a session holds the lock, a candidate and a
    ...    confirmed commit when the CP dies (killed, so no session end
    ...    runs and the datastore's open is what reverts); the next CP
    ...    serves the pre-commit generation, the lock is free, the
    ...    candidate is a fresh copy of running and the UP re-associates.
    Connect As Ems
    ${base} =    Config Leaf    ${cp}    ${description}
    ${r} =    Netconf Lock    ems    running
    Reply Should Be Ok    ${r}    lock
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>unconfirmed</description></config></system>' }}
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems    confirmed=${True}    timeout=600
    Reply Should Be Ok    ${r}    confirmed commit
    ${r} =    Netconf Edit Config    ems    candidate    ${{ '<system xmlns="urn:v6n:osvbng:system"><config><description>half-typed</description></config></system>' }}
    Reply Should Be Ok    ${r}    a candidate left open
    Config Leaf Should Be    ${cp}    ${description}    unconfirmed
    ${serving} =    Count Log Lines    ${cp}    "msg":"osvbng-cp serving"
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Run Process    docker    kill    -s    KILL    ${cp}
    Run Process    docker    start    ${cp}
    Wait For New Log Line    ${cp}    "msg":"osvbng-cp serving"    ${serving}    timeout=120s
    Log Line Present    ${cp}    unconfirmed commit found at open, reverting
    Run Keyword And Ignore Error    Netconf Drop    ems
    Wait Until Keyword Succeeds    60s    2s    Connect As Ems
    Config Leaf Should Be    ${cp}    ${description}    ${base}
    ${r} =    Netconf Lock    ems    running
    Reply Should Be Ok    ${r}    the lock after the restart
    ${r} =    Netconf Get Config    ems    candidate    ${system-filter}
    Should Not Contain    ${r}[xml]    half-typed    the candidate survived the restart
    Should Not Contain    ${r}[xml]    unconfirmed
    ${r} =    Netconf Unlock    ems    running
    Reply Should Be Ok    ${r}    unlock
    Netconf Close    ems
    Wait For UP Attached    ${up1}    timeout=120s
    Wait For New Audit Clean    ${cp}    ${audits}

*** Keywords ***
Deploy NETCONF Lab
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

Destroy NETCONF Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    34-netconf    ${cover-nodes}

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
