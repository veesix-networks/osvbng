# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       What every guide's suite shares: the configuration is
...                 read out of the guide's own page and committed with
...                 the commands the page gives, and what the page says
...                 to look at is read through the CLI it names, so the
...                 suite fails when the page stops being true.
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            osvbng.robot

*** Keywords ***
Guide Configuration
    [Documentation]    The one JSON document docs/guides/<guide>.md
    ...    prints, as printed.
    [Arguments]    ${guide}
    ${result} =    Run Process    python3    ${CURDIR}/lib/guide.py    config    ${CURDIR}/../docs/guides/${guide}.md
    Should Be Equal As Integers    ${result.rc}    0    ${result.stderr}
    RETURN    ${result.stdout}

Empty The Box
    [Documentation]    Running with nothing in it, which is where a
    ...    guide starts; on a standing lab this removes what an earlier
    ...    run committed, pools and a user plane's launch settings
    ...    among it, which are changes the commit has to be told are
    ...    meant.
    [Arguments]    ${cp}
    Run Process    docker    exec    ${cp}    /usr/bin/osvbng    discard
    Run CLI    ${cp}    configure
    Run CLI    ${cp}    delete    /
    Run CLI    ${cp}    commit    -m    an empty box    -acknowledge    entity-disruptive    -acknowledge    dataplane-restart

Commit The Guide
    [Documentation]    The three commands under the guide's
    ...    configuration: configure, set / with the document, commit.
    ...    The box runs already, where a guide's launch settings are for
    ...    one that is about to start, so the restart they would take is
    ...    acknowledged; a guide with none has nothing of the class.
    [Arguments]    ${cp}    ${guide}    ${message}
    ${document} =    Guide Configuration    ${guide}
    Run CLI    ${cp}    configure
    Run CLI    ${cp}    set    /    ${document}
    ${out} =    Run CLI    ${cp}    commit    -m    ${message}    -acknowledge    dataplane-restart
    Should Match Regexp    ${out}    ^committed generation \\d+$

The User Plane Applied It
    [Documentation]    `osvbng show user-planes` reads the user plane
    ...    associated with a clean audit, and `osvbng show components`
    ...    every component with nothing left to apply.
    [Arguments]    ${cp}    ${user_plane}
    ${rows} =    CLI Table    ${cp}    user-planes
    ${mine} =    Evaluate    [r for r in $rows if r['name'] == $user_plane]
    Length Should Be    ${mine}    1    ${user_plane} is not in: ${rows}
    Should Be Equal    ${mine}[0][associated]    true    ${mine}
    Should Be Equal    ${mine}[0][last-audit-clean]    true    ${mine}
    ${components} =    CLI Table    ${cp}    components
    FOR    ${component}    IN    @{components}
        Should Be Equal    ${component}[last-diff-size]    0    ${component}
        Should Be Equal    ${component}[applied-generation]    ${component}[desired-generation]    ${component}
    END

Shown Leaf Should Be
    [Documentation]    One leaf of a tree `osvbng show <path>` printed.
    [Arguments]    ${tree}    ${leaf}    ${value}
    ${found} =    Get Regexp Matches    ${tree}    (?m)^\\s*${leaf}: (.*)$    1
    Should Not Be Empty    ${found}    no ${leaf} in:\n${tree}
    Should Be Equal    ${found}[0]    ${value}    ${leaf}

Shown Counter
    [Documentation]    A counter of a tree `osvbng show <path>` printed;
    ...    one that has counted nothing is not printed and reads 0.
    [Arguments]    ${tree}    ${counter}
    ${found} =    Get Regexp Matches    ${tree}    (?m)^\\s*${counter}: (\\d+)$    1
    ${value} =    Evaluate    int($found[0]) if $found else 0
    RETURN    ${value}

Subscribers Shown Should Be
    [Documentation]    The rows of `osvbng show subscribers`, which must
    ...    be as many as given.
    [Arguments]    ${cp}    ${count}
    ${rows} =    CLI Table    ${cp}    subscribers
    Length Should Be    ${rows}    ${count}    ${rows}
    RETURN    ${rows}

Subscriber Entry
    [Documentation]    `osvbng show
    ...    /subscriber-management/subscribers/subscriber[id=<id>]`.
    [Arguments]    ${cp}    ${id}
    ${entry} =    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${id}]
    RETURN    ${entry}

Subscriber Counters Later Than
    [Documentation]    The entry's counters, once collected after the
    ...    time given and counting more packets in both directions than
    ...    the number given; returns the collection time and the lesser
    ...    of the two packet counts.
    [Arguments]    ${cp}    ${id}    ${collected}    ${packets}
    ${entry} =    Subscriber Entry    ${cp}    ${id}
    ${at} =    Get Regexp Matches    ${entry}    collected-at: (\\S+)    1
    Should Not Be Empty    ${at}    no counters yet
    Should Be True    $at[0] > $collected    still the report of ${collected}
    ${in} =    Shown Counter    ${entry}    in-packets
    ${out} =    Shown Counter    ${entry}    out-packets
    Should Be True    ${in} > ${packets} and ${out} > ${packets}    in ${in}, out ${out}, were ${packets}
    ${least} =    Evaluate    min(${in}, ${out})
    RETURN    ${at}[0]    ${least}

Pool Shown Should Hold
    [Documentation]    A pool's row of `osvbng show pools`: its
    ...    allocated and free.
    [Arguments]    ${cp}    ${pool}    ${allocated}    ${free}=\\d+
    ${pools} =    Run CLI    ${cp}    show    pools
    Should Match Regexp    ${pools}    (?m)^${pool}\\s+\\S+\\s+\\S+\\s+\\S+\\s+${allocated}\\s+${free}$    ${pool} in:\n${pools}

Shown Counters Should Have Added
    [Documentation]    What each counter of a statistics tree gained
    ...    since the earlier `show` of it: a number, or `some` for at
    ...    least one.
    [Arguments]    ${before}    ${now}    @{wants}
    FOR    ${counter}    ${want}    IN    @{wants}
        ${was} =    Shown Counter    ${before}    ${counter}
        ${is} =    Shown Counter    ${now}    ${counter}
        ${added} =    Evaluate    ${is} - ${was}
        IF    $want == 'some'
            Should Be True    ${added} > 0    ${counter} was ${was}, is ${is}
        ELSE
            Should Be Equal As Integers    ${added}    ${want}    ${counter} was ${was}, is ${is}
        END
    END

Shown Tunnel To
    [Documentation]    The entry of `osvbng show
    ...    /subscriber-management/l2tp/tunnels` whose peer is the
    ...    address and which is established; one, never two.
    [Arguments]    ${cp}    ${peer}
    ${out} =    Run CLI    ${cp}    show    /subscriber-management/l2tp/tunnels
    ${entries} =    Evaluate    [e for e in re.split(r'(?m)^(?=tunnel\\[)', $out) if re.search(r'(?m)^ {4}peer-address: ' + re.escape($peer) + r'$', e) and ' state: ESTABLISHED' in e]    modules=re
    Length Should Be    ${entries}    1    established tunnels to ${peer} in:\n${out}
    RETURN    ${entries}[0]

No Tunnel Shown To
    [Arguments]    ${cp}    ${peer}
    ${out} =    Run CLI    ${cp}    show    /subscriber-management/l2tp/tunnels
    ${entries} =    Evaluate    [e for e in re.split(r'(?m)^(?=tunnel\\[)', $out) if re.search(r'(?m)^ {4}peer-address: ' + re.escape($peer) + r'$', e) and ' state: ESTABLISHED' in e]    modules=re
    Length Should Be    ${entries}    0    tunnels still established to ${peer}:\n${out}

Running Configuration
    [Documentation]    The CP's running configuration in a form two
    ...    reads can be compared in (lib/guide.py running).
    [Arguments]    ${cp}
    ${result} =    Run Process    python3    ${CURDIR}/lib/guide.py    running    ${cp}
    Should Be Equal As Integers    ${result.rc}    0    ${result.stderr}
    RETURN    ${result.stdout}

An Engineer Ends Where The Guide Does
    [Documentation]    The guide's configuration typed through the CLI
    ...    a command at a time from the suite's walk (lib/engineer.py):
    ...    with no seed, every step in order and committed alone; with
    ...    one, the same walk with a person's detours chosen by the
    ...    seed, a mistyped word, a value of the wrong type, a wrong
    ...    value noticed and fixed, ? part way down a command, a
    ...    discard, a step committed ahead of the one it needs, and
    ...    commits that take several steps at once. Every command that
    ...    must be refused is, with the candidate left as it was, and
    ...    the running configuration at the end is the one the guide
    ...    gives when it is committed whole. The transcript is in the
    ...    log; a failure names its seed, which runs it again.
    [Arguments]    ${cp}    ${guide}    ${walk}    ${seed}=${EMPTY}
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    ${guide}    the guide, whole
    ${whole} =    Running Configuration    ${cp}
    Empty The Box    ${cp}
    @{args} =    Create List    ${CURDIR}/lib/engineer.py    ${cp}    ${walk}
    IF    $seed != ''    Append To List    ${args}    --seed    ${seed}
    ${result} =    Run Process    python3    @{args}    stderr=STDOUT
    Log    ${result.stdout}
    ${last} =    Evaluate    $result.stdout.strip().splitlines()[-1]
    Should Be Equal As Integers    ${result.rc}    0    ${last}
    ${walked} =    Running Configuration    ${cp}
    Should Be Equal    ${walked}    ${whole}    the engineer's configuration is not the guide's (seed ${seed})
