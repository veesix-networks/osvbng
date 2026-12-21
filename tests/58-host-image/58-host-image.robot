# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The VM image of a release (ADR 0098 point 10, IMG-1, osvbng #549):
built by the script release.yml runs (deploy/image/build.sh), which
boots Debian 13's cloud image under KVM and installs a bundle in it
with `osvbng install --packages-only`, then started here as whoever
downloads it starts it, with a cloud-init seed of their own
(tests/lib/host-vm.sh with the image as its base).

The image holds both roles' packages, no node settings and nothing
running, and nothing of the guest it was built in. Its login is the
user osvbng on the console, with a password that must be changed at
once (ADR 0100). The node step is
then run on its serial console with the guest's route to Debian's
archive removed: `osvbng install` with no bundle named asks the
settings and finishes from the bundle the image keeps, with apt
installing nothing. The role taken is a control plane alone, so the
user plane's program is removed and `osvbng update` reads the role the
host has.

No topology stands around this guest: a subscriber through a host
installed by the same code is tests/56-host-packages'.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../host.robot

Suite Setup         Build And Start The Image
Suite Teardown      Stop The Image

*** Variables ***
${lab-name}         osvbng-host-image
${bundles}          ${HOST_WORK}/bundles
${image}            ${HOST_WORK}/osvbng-0.0.1-debian13-amd64.qcow2
${build}            ${CURDIR}/../../deploy/image/build.sh
# QEMU's user network gives the guest this address.
${guest-address}    10.0.2.15

*** Test Cases ***
The Image Holds The Release's Packages And Nothing Runs
    FOR    ${package}    IN    osvbng    osvbng-cp    osvbng-up
        Installed Version Should Be    ${package}    0.0.1
    END
    FOR    ${unit}    IN    osvbng-cp    osvbng-up    vpp    frr
        Unit Should Be    ${unit}    inactive
    END
    ${enabled} =    In The Guest Should Succeed    systemctl is-enabled osvbng-cp osvbng-up vpp frr || true
    Should Be Equal    ${enabled.split()}    ${{ ['disabled', 'disabled', 'masked', 'masked'] }}
    ${rc}    ${out} =    In The Guest    pgrep -x vpp_main
    Should Not Be Equal As Integers    ${rc}    0    VPP runs in a fresh image: ${out}
    ${rc}    ${out} =    In The Guest    test -e /etc/systemd/system/osvbng-up.service.d/cpus.conf
    Should Not Be Equal As Integers    ${rc}    0    the image carries a node's settings
    ${status} =    In The Guest Should Succeed    osvbng update status
    Should Contain    ${status}    last update: none

The Image Boots Debian's Generic Kernel With The NICs' Drivers
    [Documentation]    The cloud kernel Debian's image boots has no
    ...    driver for most real NICs, and the installer refuses a port
    ...    on none (osvbng #621): the image runs the generic kernel,
    ...    alone, with the drivers of every NIC family the installer
    ...    takes.
    ${kernel} =    In The Guest Should Succeed    uname -r
    Should Not Contain    ${kernel}    cloud
    ${cloud} =    In The Guest Should Succeed    ls /boot | grep -c cloud || true
    Should Be Equal As Integers    ${cloud}    0
    FOR    ${module}    IN    mlx5_core    ixgbe    ixgbevf    i40e    iavf    ice    vfio-pci
        In The Guest Should Succeed    modinfo -n ${module}
    END

The Image Carries Nothing Of The Guest It Was Built In
    [Documentation]    What the build copied in is gone, the only key
    ...    that logs in is this boot's, and the identity is this
    ...    boot's: a machine id and SSH host keys made on first boot.
    ${left} =    In The Guest Should Succeed    find /root -maxdepth 1 -type f ! -name ".*" | wc -l
    Should Be Equal As Integers    ${left}    0
    ${ours} =    Get File    ${GUEST_DIR}/key.pub
    ${keys} =    In The Guest Should Succeed    cat /root/.ssh/authorized_keys
    Should Be Equal    ${keys.strip()}    ${ours.strip()}
    ${id} =    In The Guest Should Succeed    cat /etc/machine-id
    Should Match Regexp    ${id}    ^[0-9a-f]{32}$
    In The Guest Should Succeed    test -s /etc/ssh/ssh_host_ed25519_key.pub

The Image's Login Is osvbng On The Console, To Be Changed At Once, And Not Over SSH
    [Documentation]    ADR 0100: the published password is the user's,
    ...    it is expired so the first login must change it, the user
    ...    has sudo, and SSH takes no password at all, so the login
    ...    works where the operator's hands are and nowhere else.
    # The hash never leaves the guest: it is full of dollar signs.
    ${same} =    In The Guest Should Succeed    perl -e 'my $h = (getpwnam("osvbng"))[1]; print crypt("osvbng", $h) eq $h ? "yes" : "no"'
    Should Be Equal    ${same}    yes    the image's password is not the documented one
    ${age} =    In The Guest Should Succeed    chage -l osvbng
    Should Match Regexp    ${age}    Last password change\\s*: password must be changed
    ${groups} =    In The Guest Should Succeed    id -nG osvbng
    Should Contain    ${groups.split()}    sudo
    In The Guest Should Succeed    command -v sudo
    ${sshd} =    In The Guest Should Succeed    sshd -T
    Should Match Regexp    ${sshd}    (?m)^passwordauthentication no$
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o BatchMode=yes -o PubkeyAuthentication=no -o PreferredAuthentications=password,keyboard-interactive -p 2456 osvbng@127.0.0.1 true 2>&1
    Should Not Be Equal As Integers    ${rc}    0    a password login over SSH was let in
    Should Contain    ${out}    Permission denied (publickey)

With No Route To Debian The Node Step Asks Its Settings And Finishes From The Kept Bundle
    [Documentation]    No bundle is named. The package step is the
    ...    image's, done earlier; the check still runs, on the bundle
    ...    kept. The one apt command is the removal of the role this
    ...    host does not take, which needs no archive.
    In The Guest Should Succeed    ip route del default
    ${rc}    ${out} =    On The Console    300    osvbng install
    ...    What does this host run.*:${SPACE}    cp
    ...    Address this control plane listens on.*:${SPACE}    ${guest-address}
    Should Be Equal As Integers    ${rc}    0    the node step failed: ${out}
    Should Contain    ${out}    [2/5] install the packages: done earlier
    # The kernel writes to the same console, so a step's "ok" is not
    # always beside its name; the last line is the install's own.
    Should Contain    ${out}    [1/5] check the host and the bundle
    Should Contain    ${out}    [5/5] start the services
    Should Contain    ${out}    osvbng is installed.
    Should Not Contain    ${out}    FAILED
    ${log} =    In The Guest Should Succeed    cat /var/log/osvbng/install.log
    # The install runs apt through env with no archive (ADR 0126).
    @{installs} =    Get Regexp Matches    ${log}    (?m)^\\+ env \\[DEBIAN_FRONTEND=noninteractive apt-get .* install -y
    Length Should Be    ${installs}    1    apt installed again on the node: the image's own install is the one
    # A control plane alone sheds the user plane's packages, and what
    # they needed with them, by dpkg; its own and Redis stay.
    @{removed} =    Get Regexp Matches    ${log}    (?m)^\\+ dpkg \\[--remove (.*)\\]$    1
    Length Should Be    ${removed}    1    the node step did not shed the user plane's packages once
    @{gone} =    Split String    ${removed}[0]
    FOR    ${package}    IN    osvbng-up    osvbng-dataplane    vpp    frr    libyang3
        List Should Contain Value    ${gone}    ${package}
    END
    FOR    ${package}    IN    osvbng    osvbng-cp    redis-server
        List Should Not Contain Value    ${gone}    ${package}
    END

The Host Runs The Role It Took And Holds Only Its Program
    Unit Should Be    osvbng-cp    active
    In The Guest Should Succeed    osvbng show /system/state/converged
    ${env} =    In The Guest Should Succeed    cat /etc/osvbng/cp.env
    Should Contain    ${env}    -listen=${guest-address}:9500
    ${rc}    ${out} =    In The Guest    dpkg-query -W -f "\\\${db:Status-Status}" osvbng-up
    Should Not Be Equal    ${out.strip()}    installed    the user plane's agent is still installed on a control plane
    ${status} =    In The Guest Should Succeed    osvbng update status
    Should Match Regexp    ${status}    (?m)^osvbng-cp\\s+0\\.0\\.1$
    Should Not Match Regexp    ${status}    (?m)^osvbng-up\\s

*** Keywords ***
Build And Start The Image
    ${keep} =    Lab Is Kept
    ${running} =    Guest Is Running
    IF    ${keep} and ${running}    RETURN
    Run And Return Rc And Output    ${HOST_VM} down ${GUEST_DIR}
    Make Host Work Directory
    ${result} =    Run Process    ${HOST_BUNDLES}    ${bundles}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the releases did not build: ${result.stdout}
    # The run's key is in the image as a self-builder's would be.
    ${result} =    Run Process    ${build}    ${bundles}/first.bundle    ${bundles}/osvbng    ${image}    ${bundles}/test.pub
    ...    stderr=STDOUT    timeout=30min
    Log    ${result.stdout}
    Should Be Equal As Integers    ${result.rc}    0    the image did not build: ${result.stdout}
    Set Environment Variable    OSVBNG_VM_BASE    ${image}
    ${result} =    Run Process    ${HOST_VM}    up    ${GUEST_DIR}    stderr=STDOUT    timeout=20min
    Should Be Equal As Integers    ${result.rc}    0    the image did not start: ${result.stdout}
    Wait For The Guest    300

Stop The Image
    Capture Guest Logs    ${lab-name}    ${TEST_LOG_DIR}
    ${keep} =    Lab Is Kept
    IF    ${keep}    RETURN
    Run And Return Rc And Output    ${HOST_VM} down ${GUEST_DIR}
    Remove File    ${image}
