# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 21-cli-openapi as the CLI over the mi service's transaction verbs
(vbng #380; research/gnmi-listener.md GL-13 to GL-19, GL-21; design/
operational-state.md "configure, set, delete, diff, commit and
discard"): two operators, alice and bob, each a token principal on the
TLS listener, drive osvbng from the CP container against its management
address. The help lists every verb; a candidate takes the base
configuration as one JSON document and commits it; show renders a
table and a tree; a set and commit changes running and a set and
discard leaves it; the same principal's second configure is refused
naming the open candidate's base; the other principal's candidate is
refused at commit once running moved and is kept for a retry or a
discard; a disruptive change (a circuit's tag) is shown with its class
by diff and committed only with the class acknowledged; a value the
schema refuses never reaches the CP; a discard with nothing open is
refused. Every running value is read back over gnmic with a password
user, the oracle beside the CLI (ADR 0044 point 11).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot

Suite Setup         Deploy CLI Lab
Suite Teardown      Destroy CLI Lab
Test Setup          Discard Leftover Candidates

*** Variables ***
${lab-name}         osvbng-cli-config
${lab-file}         ${CURDIR}/27-cli-config.clab.yml
${cp}               clab-${lab-name}-cp
${cover-nodes}      cp
${tls}              ${CURDIR}/config/tls
${cp-addr}          172.31.100.10:9339
@{alice}            -addr    ${cp-addr}    -ca    /tls/ca.pem    -server-name    osvbng-cp    -token-file    /tls/token.alice
@{bob}              -addr    ${cp-addr}    -ca    /tls/ca.pem    -server-name    osvbng-cp    -token-file    /tls/token.bob
${description}      /subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/description
${vid}              /access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid

*** Test Cases ***
The Help Lists Every Verb
    [Documentation]    GL-21: osvbng help prints the usage and exits 0,
    ...    with no CP involved.
    ${out} =    CLI Should Answer    ${cp}    help
    FOR    ${verb}    IN    show    watch    clear    announce    configure    set    delete    diff    commit    discard
        Should Contain    ${out}    \n${SPACE}${SPACE}${verb}    the help lacks ${verb}
    END

A Candidate Takes The Base Configuration And Commits It
    [Documentation]    GL-13, GL-14: configure opens the candidate at
    ...    generation 0, set / takes the whole document, diff lists the
    ...    creates, commit answers generation 1 and every component
    ...    reports it applied.
    Wait For Log Line    ${cp}    "msg":"gnmi serving","listen":"[::]:9339","tls":true
    ${out} =    CLI Should Answer    ${cp}    @{alice}    configure
    Should Be Equal    ${out}    candidate opened at generation 0
    ${document} =    Get File    ${CURDIR}/config/cp/config.json
    CLI Should Answer    ${cp}    @{alice}    set    /    ${document}
    ${out} =    CLI Should Answer    ${cp}    @{alice}    diff
    Should Contain    ${out}    create /subscriber-management/ipv4-pools/ipv4-pool[name=homes]
    ${out} =    CLI Should Answer    ${cp}    @{alice}    commit    -m    base configuration
    Should Be Equal    ${out}    committed generation 1
    ${prefix} =    TLS Config Leaf    ${tls}    ${cp-addr}    lab    lab-password    /subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/prefix
    Should Be Equal    ${prefix}    10.1.1.0/24
    Wait Until Keyword Succeeds    30s    1s    Components Over TLS Should Report    1

Show Renders A Table And A Tree
    [Documentation]    OS-37 over the TLS listener: a list as a table
    ...    with its header, a container as a tree.
    ${out} =    CLI Should Answer    ${cp}    @{alice}    show    components
    Should Match Regexp    ${out}    (?m)^name\\s+applied-generation
    Should Contain    ${out}    access
    ${out} =    CLI Should Answer    ${cp}    @{alice}    show    /subscriber-management/ipv4-pools/ipv4-pool[name=homes]
    Should Contain    ${out}    prefix: 10.1.1.0/24

A Set And Commit Changes Running
    [Documentation]    GL-14, GL-18: the leaf set in the candidate, shown
    ...    by diff as a create, is running after the commit with its
    ...    message.
    CLI Should Answer    ${cp}    @{alice}    configure
    CLI Should Answer    ${cp}    @{alice}    set    ${description}    robot-commit-test
    ${out} =    CLI Should Answer    ${cp}    @{alice}    diff
    Should Be Equal    ${out}    create ${description} = robot-commit-test
    ${out} =    CLI Should Answer    ${cp}    @{alice}    commit    -m    robot commit
    Should Be Equal    ${out}    committed generation 2
    ${value} =    TLS Config Leaf    ${tls}    ${cp-addr}    lab    lab-password    ${description}
    Should Be Equal    ${value}    robot-commit-test

A Set And Discard Leaves Running Unchanged
    [Documentation]    GL-17.
    CLI Should Answer    ${cp}    @{alice}    configure
    CLI Should Answer    ${cp}    @{alice}    set    ${description}    robot-discard-test
    ${out} =    CLI Should Answer    ${cp}    @{alice}    discard
    Should Be Equal    ${out}    candidate discarded
    ${value} =    TLS Config Leaf    ${tls}    ${cp-addr}    lab    lab-password    ${description}
    Should Be Equal    ${value}    robot-commit-test

A Second Configure By The Same Principal Is Refused
    [Documentation]    GL-15: one candidate per principal; the refusal
    ...    names the open candidate's base, and discard is the way out.
    CLI Should Answer    ${cp}    @{alice}    configure
    CLI Should Be Refused    ${cp}    alice already holds a candidate opened at generation 2    @{alice}    configure
    CLI Should Answer    ${cp}    @{alice}    discard

Another Principal's Candidate Is Refused At Commit Once Running Moved
    [Documentation]    GL-16: bob's candidate was opened at generation 2;
    ...    alice commits generation 3 under it; bob's commit is refused
    ...    as a whole (Aborted) and his candidate is kept, so he can
    ...    diff it and discard it; running holds alice's value.
    CLI Should Answer    ${cp}    @{alice}    configure
    CLI Should Answer    ${cp}    @{bob}    configure
    CLI Should Answer    ${cp}    @{alice}    set    ${description}    alice
    CLI Should Answer    ${cp}    @{bob}    set    ${description}    bob
    ${out} =    CLI Should Answer    ${cp}    @{alice}    commit
    Should Be Equal    ${out}    committed generation 3
    CLI Should Be Refused    ${cp}    Aborted    @{bob}    commit
    ${out} =    CLI Should Answer    ${cp}    @{bob}    diff
    Should Contain    ${out}    update ${description} = bob (was robot-commit-test)
    CLI Should Answer    ${cp}    @{bob}    discard
    ${value} =    TLS Config Leaf    ${tls}    ${cp-addr}    lab    lab-password    ${description}
    Should Be Equal    ${value}    alice

A Disruptive Change Needs Its Acknowledgement
    [Documentation]    GL-18 (ADR 0022, CFG-45): a circuit's tag change
    ...    is entity-disruptive; diff shows the class and the circuit,
    ...    the commit is refused until the class is acknowledged.
    CLI Should Answer    ${cp}    @{alice}    configure
    CLI Should Answer    ${cp}    @{alice}    set    ${vid}    9
    ${out} =    CLI Should Answer    ${cp}    @{alice}    diff
    Should Be Equal    ${out}    update ${vid} = 9 (was 7)${SPACE}${SPACE}\[entity-disruptive: circuit ac-1]
    CLI Should Be Refused    ${cp}    FailedPrecondition    @{alice}    commit
    ${out} =    CLI Should Answer    ${cp}    @{alice}    commit    -acknowledge    entity-disruptive    -m    move the circuit
    Should Be Equal    ${out}    committed generation 4
    ${value} =    TLS Config Leaf    ${tls}    ${cp-addr}    lab    lab-password    ${vid}
    Should Be Equal As Integers    ${value}    9

A Value The Schema Refuses Never Reaches The CP
    [Documentation]    The CLI types a leaf's value against the schema
    ...    built into the binary before the call; a number that is not
    ...    one, a boolean that is not one, a leaf the schema lacks and a
    ...    node without a JSON document are refused with no candidate
    ...    open and nothing on the CP's audit line.
    ${before} =    Count Log Lines    ${cp}    "rpc":"Edit"
    CLI Should Be Refused    ${cp}    takes a number    @{alice}    set    ${vid}    nine
    CLI Should Be Refused    ${cp}    takes true or false    @{alice}    set    /subscriber-management/ipoe/profiles/profile[name=dhcp-std]/ipv4/config/enabled    maybe
    CLI Should Be Refused    ${cp}    no such schema node    @{alice}    set    ${description}-colour    red
    CLI Should Be Refused    ${cp}    JSON document    @{alice}    set    /subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config    not-json
    ${after} =    Count Log Lines    ${cp}    "rpc":"Edit"
    Should Be Equal As Integers    ${after}    ${before}    an edit reached the CP

A Discard Or Commit With Nothing Open Is Refused
    CLI Should Be Refused    ${cp}    no candidate is open    @{alice}    discard
    CLI Should Be Refused    ${cp}    no candidate is open    @{alice}    commit
    CLI Should Be Refused    ${cp}    no candidate is open    @{alice}    diff

The Generations Record The Principal And The Frontend
    [Documentation]    GL-18: the CP's audit lines carry who committed
    ...    through which frontend; the mi frontend's commits are alice's
    ...    four and nobody else's.
    ${alice-commits} =    Count Log Lines    ${cp}    "msg":"committed","principal":"alice","frontend":"mi"
    Should Be Equal As Integers    ${alice-commits}    4
    ${bob-commits} =    Count Log Lines    ${cp}    "msg":"committed","principal":"bob"
    Should Be Equal As Integers    ${bob-commits}    0
    ${bob-refused} =    Count Log Lines    ${cp}    "msg":"commit refused","principal":"bob"
    Should Be Equal As Integers    ${bob-refused}    1

Words Name The Same Node As Its Path
    [Documentation]    ADR 0121 points 1 to 3 and 6 (YCLI-3, YCLI-4,
    ...    YCLI-6): a command's words down the model reach the node its
    ...    datastore path does, with config and state not typed. The
    ...    diff, which is the CP's, shows the same path whichever way
    ...    the leaf was named; a leaf that holds several values gains
    ...    and loses one by its value; a list entry is made by its key
    ...    alone; show by words reads what show by path reads; a last
    ...    word of ? says what may follow and opens nothing.
    CLI Should Answer    ${cp}    @{alice}    configure
    CLI Should Answer    ${cp}    @{alice}    set    subscriber-management    ipv4-pools    ipv4-pool    homes    description    said in words
    CLI Should Answer    ${cp}    @{alice}    set    subscriber-management    ipv4-pools    ipv4-pool    homes    dns-server    192.0.2.53
    CLI Should Answer    ${cp}    @{alice}    set    subscriber-management    aaa    users    user    WORDS-1
    ${out} =    CLI Should Answer    ${cp}    @{alice}    diff
    Should Contain    ${out}    ${description} = said in words
    Should Contain    ${out}    /subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/dns-server
    Should Contain    ${out}    create /subscriber-management/aaa/users/user[username=WORDS-1]
    CLI Should Answer    ${cp}    @{alice}    commit    -m    by words
    ${by-words} =    CLI Should Answer    ${cp}    @{alice}    show    subscriber-management    ipv4-pools    ipv4-pool    homes
    ${by-path} =    CLI Should Answer    ${cp}    @{alice}    show    /subscriber-management/ipv4-pools/ipv4-pool[name=homes]
    Should Be Equal    ${by-words}    ${by-path}
    Should Contain    ${by-words}    description: said in words
    Should Contain    ${by-words}    192.0.2.53
    ${leaf} =    CLI Should Answer    ${cp}    @{alice}    show    subscriber-management    ipv4-pools    ipv4-pool    homes    description
    Should Be Equal    ${leaf}    said in words
    # One value of the several leaves, the others stay.
    CLI Should Answer    ${cp}    @{alice}    configure
    CLI Should Answer    ${cp}    @{alice}    delete    subscriber-management    ipv4-pools    ipv4-pool    homes    dns-server    192.0.2.53
    CLI Should Answer    ${cp}    @{alice}    delete    subscriber-management    aaa    users    user    WORDS-1
    CLI Should Answer    ${cp}    @{alice}    commit    -m    one value and one entry removed by words
    ${after} =    CLI Should Answer    ${cp}    @{alice}    show    subscriber-management    ipv4-pools    ipv4-pool    homes
    Should Not Contain    ${after}    192.0.2.53
    Should Contain    ${after}    description: said in words
    # ? needs no candidate and sends nothing.
    ${before} =    Count Log Lines    ${cp}    "rpc":"Edit"
    ${help} =    CLI Should Answer    ${cp}    @{alice}    set    subscriber-management    ipv4-pools    ipv4-pool    homes    ?
    Should Match Regexp    ${help}    (?m)^range-start\\s+string
    Should Not Contain    ${help}    config
    CLI Should Be Refused    ${cp}    has no "colour"    @{alice}    set    subscriber-management    ipv4-pools    ipv4-pool    homes    colour    red
    ${edits} =    Count Log Lines    ${cp}    "rpc":"Edit"
    Should Be Equal As Integers    ${edits}    ${before}    an edit reached the CP

An Installed Pack Is Kept And Its Aliases Are Words
    [Documentation]    ADR 0121's fourth amendment: the pack the docs
    ...    ship (docs/manage/packs/short.pack) is installed in the CP's
    ...    container, and every later launch of the CLI, each its own
    ...    process, finds it: an alias is replaced by the words it
    ...    stands for, the diff shows the node's own path, ? lists the
    ...    alias with its pack, a second pack that gives a word the
    ...    first has is refused naming both, and after the pack is
    ...    removed the word is the model's to refuse again.
    ${result} =    Run Process    docker    cp    ${CURDIR}/../../docs/manage/packs/short.pack    ${cp}:/tmp/short.pack
    Should Be Equal As Integers    ${result.rc}    0    ${result.stderr}
    Run Process    docker    exec    ${cp}    /usr/bin/osvbng    pack    remove    short
    ${out} =    Run CLI    ${cp}    pack    install    /tmp/short.pack
    Should Contain    ${out}    installed pack short: 8 aliases
    ${out} =    Run CLI    ${cp}    pack    list
    Should Match Regexp    ${out}    (?m)^short\\s+8\\s
    CLI Should Answer    ${cp}    @{alice}    configure
    ${out} =    CLI Should Answer    ${cp}    @{alice}    set    pool    homes    description    said through a pack
    Should Be Equal    ${out}    set ${description}
    ${out} =    CLI Should Answer    ${cp}    @{alice}    diff
    Should Contain    ${out}    ${description} = said through a pack
    CLI Should Answer    ${cp}    @{alice}    discard
    ${by-alias} =    CLI Should Answer    ${cp}    @{alice}    show    pool    homes
    ${by-path} =    CLI Should Answer    ${cp}    @{alice}    show    /subscriber-management/ipv4-pools/ipv4-pool[name=homes]
    Should Be Equal    ${by-alias}    ${by-path}
    ${help} =    Run CLI    ${cp}    set    ?
    Should Match Regexp    ${help}    (?m)^pool <name>\\s+alias \\(pack short\\)
    # A second pack that gives a word the first has.
    Create File    ${TEMPDIR}/other.pack    name other\nalias pool {name} = nat pools pool {name}\n
    ${result} =    Run Process    docker    cp    ${TEMPDIR}/other.pack    ${cp}:/tmp/other.pack
    Should Be Equal As Integers    ${result.rc}    0    ${result.stderr}
    ${result} =    CLI Result    ${cp}    pack    install    /tmp/other.pack
    Should Be Equal As Integers    ${result.rc}    1    ${result.stdout}
    Should Contain    ${result.stderr}    both define alias pool
    ${out} =    Run CLI    ${cp}    pack    remove    short
    Should Contain    ${out}    removed pack short
    CLI Should Be Refused    ${cp}    the top has no "pool"    @{alice}    show    pool    homes

*** Keywords ***
Discard Leftover Candidates
    [Documentation]    A failed case leaves its candidate open under its
    ...    principal; every case starts with none, so one failure does
    ...    not fail the rest.
    CLI Result    ${cp}    @{alice}    discard
    CLI Result    ${cp}    @{bob}    discard

Deploy CLI Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Reset Coverage    ${cover-nodes}
    ${result} =    Run Process    ${CURDIR}/../lib/lab-certs.sh    ${tls}    172.31.100.10
    Should Be Equal As Integers    ${result.rc}    0    certificates: ${result.stdout} ${result.stderr}
    Create File    ${tls}/token.alice    alice-token\n
    Create File    ${tls}/token.bob    bob-token\n
    Deploy Topology    ${lab-file}

Destroy CLI Lab
    Destroy Topology    ${lab-file}    ${cp}
    Harvest Coverage    27-cli-config    ${cover-nodes}

Components Over TLS Should Report
    [Documentation]    Every component reports the generation applied
    ...    with an empty diff, read through the TLS listener.
    [Arguments]    ${generation}
    ${out} =    gnmic Should Answer    ${tls}    -a    ${cp-addr}    --tls-ca    /tls/ca.pem    --tls-server-name    osvbng-cp
    ...    -u    lab    -p    lab-password    get    --type    state    --path    /system/components    -e    json_ietf
    ${components} =    Evaluate    json.loads($out)[0]['updates'][0]['values']['system/components']['component']    modules=json
    FOR    ${c}    IN    @{components}
        Should Be Equal As Strings    ${c}[state][applied-generation]    ${generation}    ${c}[name] applied ${c}[state][applied-generation]
        Should Be Equal As Integers    ${c}[state][last-diff-size]    0    ${c}[name] has a diff left
    END
