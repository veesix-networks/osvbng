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
    ...    run committed, pools that have held leases among it, which
    ...    is a change the commit has to be told is meant.
    [Arguments]    ${cp}
    Run Process    docker    exec    ${cp}    /usr/bin/osvbng    discard
    Run CLI    ${cp}    configure
    Run CLI    ${cp}    delete    /
    Run CLI    ${cp}    commit    -m    an empty box    -acknowledge    entity-disruptive

Commit The Guide
    [Documentation]    The three commands under the guide's
    ...    configuration: configure, set / with the document, commit.
    [Arguments]    ${cp}    ${guide}    ${message}
    ${document} =    Guide Configuration    ${guide}
    Run CLI    ${cp}    configure
    Run CLI    ${cp}    set    /    ${document}
    ${out} =    Run CLI    ${cp}    commit    -m    ${message}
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
