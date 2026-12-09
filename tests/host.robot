# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       A host installed from the packages (ADR 0098): a
...                 Debian 13 guest under KVM (lib/host-vm.sh), read
...                 over SSH and over its serial console
...                 (lib/host-console.py) as an operator's box is.
...                 Nothing of the product is a container here, so
...                 these stand in for osvbng.robot's docker keywords:
...                 the box's own `osvbng` command, systemctl, dpkg
...                 and its processes. A suite names ${logical-up}.
Library             OperatingSystem
Library             String
Library             Process

*** Variables ***
${HOST_VM}              ${CURDIR}/lib/host-vm.sh
${HOST_CONSOLE}         ${CURDIR}/lib/host-console.py
${HOST_BUNDLES}         ${CURDIR}/lib/host-bundles.sh
# Under the labs' directory, which is root's: a suite's setup makes
# this one its account's (Make Host Work Directory).
${HOST_WORK}            /tmp/vbng-lab/host-packages
${GUEST_DIR}            ${HOST_WORK}/vm

*** Keywords ***
Make Host Work Directory
    [Documentation]    The directory and everything in it, for the
    ...    account running the suite: what another account's run left
    ...    inside (a session's by hand, then the nightly's runner) was
    ...    not this account's to remove, and suites 56 and 58 failed
    ...    every nightly at `rm: cannot remove ... Permission denied`.
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    sudo mkdir -p ${HOST_WORK} && sudo chown -R $(id -u):$(id -g) ${HOST_WORK}
    Should Be Equal As Integers    ${rc}    0    ${out}

Capture Guest Logs
    [Documentation]    The two units' journals, the install's log and
    ...    the serial console's, beside the containers' logs.
    [Arguments]    ${lab}    ${dir}
    Create Directory    ${dir}
    FOR    ${unit}    IN    osvbng-cp    osvbng-up
        ${rc}    ${out} =    In The Guest    journalctl -u ${unit} -o cat --no-pager
        Create File    ${dir}/${lab}-${unit}.log    ${out}
    END
    ${rc}    ${out} =    In The Guest    cat /var/log/osvbng/install.log
    Create File    ${dir}/${lab}-install.log    ${out}
    Run And Return Rc And Output    cp ${GUEST_DIR}/serial.log ${dir}/${lab}-serial.log

In The Guest
    [Documentation]    A shell command as root in the guest, over SSH;
    ...    rc and output.
    [Arguments]    ${command}
    ${result} =    Run Process    ${HOST_VM}    ssh    ${GUEST_DIR}    ${command}    stderr=STDOUT
    RETURN    ${result.rc}    ${result.stdout}

In The Guest Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    In The Guest    ${command}
    Should Be Equal As Integers    ${rc}    0    ${command}: ${out}
    RETURN    ${out.strip()}

On The Console
    [Documentation]    A command typed at a root login on the guest's
    ...    serial console, each prompt named answered there in order
    ...    (tests/lib/host-console.py); rc and everything the console
    ...    showed.
    [Arguments]    ${timeout}    ${command}    @{prompts}
    ${password} =    Run Process    ${HOST_VM}    password    ${GUEST_DIR}
    ${result} =    Run Process    ${HOST_CONSOLE}    ${GUEST_DIR}/console.sock    ${password.stdout}    ${timeout}
    ...    ${command}    @{prompts}    stderr=STDOUT
    Log    ${result.stdout}
    RETURN    ${result.rc}    ${result.stdout}

Wait For The Guest
    [Arguments]    ${seconds}
    ${result} =    Run Process    ${HOST_VM}    wait    ${GUEST_DIR}    ${seconds}    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}

Unit Should Be
    [Arguments]    ${unit}    ${state}
    ${rc}    ${out} =    In The Guest    systemctl is-active ${unit}
    Should Be Equal    ${out.strip()}    ${state}    ${unit} is ${out}

Installed Version Should Be
    [Arguments]    ${package}    ${version}
    ${rc}    ${out} =    In The Guest    dpkg-query -W -f "\\\${Version}" ${package}
    Should Be Equal    ${out.strip()}    ${version}    ${package} is at ${out}

Process Of
    [Documentation]    The PID of the one process with the name.
    [Arguments]    ${name}
    ${pid} =    In The Guest Should Succeed    pgrep -x ${name}
    Should Match Regexp    ${pid}    ^\\d+$    not one ${name} process: ${pid}
    RETURN    ${pid}

Process Should Be
    [Arguments]    ${name}    ${pid}
    ${now} =    Process Of    ${name}
    Should Be Equal    ${now}    ${pid}    ${name} was restarted

Process Should Not Be
    [Arguments]    ${name}    ${pid}
    ${now} =    Process Of    ${name}
    Should Not Be Equal    ${now}    ${pid}    ${name} was not restarted

State Leaf In The Guest
    [Arguments]    ${path}
    ${out} =    In The Guest Should Succeed    osvbng show "${path}"
    RETURN    ${out}

The User Plane Is Converged
    [Documentation]    Associated, and what it applied is what its
    ...    mirror holds (UPS-15), as the box's own command reads it.
    ${associated} =    State Leaf In The Guest    /user-planes/user-plane[name=${logical-up}]/state/associated
    Should Be Equal    ${associated}    true
    ${applied} =    State Leaf In The Guest    /user-planes/user-plane[name=${logical-up}]/state/applied-generation
    ${mirror} =    State Leaf In The Guest    /user-planes/user-plane[name=${logical-up}]/state/mirror-generation
    Should Be Equal    ${applied}    ${mirror}    applied ${applied}, mirror holds ${mirror}

Subscribers On The Control Plane Should Be
    [Documentation]    The rows of `osvbng show subscribers` under its
    ...    header.
    [Arguments]    ${expected}
    ${out} =    In The Guest Should Succeed    osvbng show subscribers
    ${rows} =    Get Line Count    ${out}
    Should Be Equal As Integers    ${rows - 1}    ${expected}    ${out}

Guest Is Running
    ${result} =    Run Process    ${HOST_VM}    running    ${GUEST_DIR}
    RETURN    ${{ $result.rc == 0 }}
