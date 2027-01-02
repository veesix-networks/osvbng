# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A running box reconfigured the way an operator does it: one small
commit at a time from the CLI, on the 03 topology with tests/12's
configuration, and after each one the three places an interface lives
are read and must agree with what was committed. The other suites load
a configuration whole or apply a prepared change; none of them changes
a live interface a leaf at a time, in the orders a person would, and
since ADR 0120 a user plane's kernel devices outlive its dataplane, so
a change applied wrongly is no longer wiped by the next restart.

Each case commits once and then asks of the member:

- the kernel device of the interface: there or gone, the addresses
  someone configured on it, the VRF device it is enslaved to;
- the VPP interface linux-cp pairs it with: its addresses;
- the user plane's log and the CP's audit: nothing refused, nothing
  found apart and sent again.

The last is what found the suite's first defect: a network instance
removed with an interface still in it deleted its Vrf first, the user
plane refused it and the CP's audit repaired it seven seconds later
(osvbng #751).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../frr.robot

Suite Setup         Deploy Reconfiguration Lab
Suite Teardown      Destroy Reconfiguration Lab

*** Variables ***
${lab-name}         osvbng-srg-switchover
${lab-file}         ${CURDIR}/../03-srg-switchover/03-srg-switchover.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${default}          /network-instances/network-instance[name=default]
${blue}             /network-instances/network-instance[name=blue]
${red}              /network-instances/network-instance[name=red]
${green}            /network-instances/network-instance[name=green]
${long-name}        CUSTOMER-MPLS-MGMT-A
${long}             /network-instances/network-instance[name=${long-name}]
${ospf-if-2}        ${default}/protocols/protocol[identifier=OSPF][name=ospf]/ospf/areas/area[id=0.0.0.0]/interfaces/interface[id=ci-core-2]
${lo-x}             {"id":"ci-lo-x","user-plane":"up-lab-1","type":"LOOPBACK","ipv4-address":["10.77.0.1/32"],"ipv6-address":["2001:db8:77::1/128"]}

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

The Configuration Commits
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Mark The Logs

# --- An interface's addresses ---

A Loopback Created By One Commit Is In The Kernel And In VPP
    Commit    a loopback    set    ${default}/interfaces/interface[id=ci-lo-x]/config    ${lo-x}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    ${EMPTY}    10.77.0.1/32    2001:db8:77::1/128
    Nothing Was Refused Or Repaired

An Address Added To A Live Interface Reaches Both
    [Documentation]    ADR 0121 point 6: a leaf-list takes one entry as
    ...    a bare value and the others stay. It asked for a JSON
    ...    document naming every address (this suite's first run).
    Commit    a second address
    ...    set    ${default}/interfaces/interface[id=ci-lo-x]/config/ipv4-address    10.77.0.2/32
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    ${EMPTY}    10.77.0.1/32    10.77.0.2/32    2001:db8:77::1/128
    Nothing Was Refused Or Repaired

An Address Removed From A Live Interface Leaves Both
    [Documentation]    ADR 0121 point 6, rfc7950 9.13.4: one entry of
    ...    a leaf-list is named by its value and deleted alone. The
    ...    value holds a "/", which the path parser took for the end of
    ...    the element, so the whole list had to be deleted and set
    ...    again (this suite's first run).
    Commit    one address less
    ...    delete    ${default}/interfaces/interface[id=ci-lo-x]/config/ipv4-address[.=10.77.0.2/32]
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    ${EMPTY}    10.77.0.1/32    2001:db8:77::1/128
    Nothing Was Refused Or Repaired

A Commit That Changes Nothing Makes No Generation
    [Documentation]    The address the interface already holds, set
    ...    again: the CLI says there is nothing to commit and the
    ...    running generation is the one of before.
    # A candidate says the generation it was opened at.
    ${before} =    Run CLI    ${cp}    configure
    Run CLI    ${cp}    set    ${default}/interfaces/interface[id=ci-lo-x]/config/ipv4-address    10.77.0.1/32
    ${out} =    Run CLI    ${cp}    commit    -m    nothing new
    Should Contain    ${out}    nothing to commit
    ${after} =    Run CLI    ${cp}    configure
    Run CLI    ${cp}    discard
    Should Be Equal    ${after}    ${before}    a commit with no change made a generation
    Nothing Was Refused Or Repaired

# --- Its state ---

An Interface Disabled Is Down In Both And Up Again When Enabled
    Commit    disabled    set    ${default}/interfaces/interface[id=ci-lo-x]/config/enabled    false
    Wait Until Keyword Succeeds    15s    1s    Interface Admin Should Be    ${up1}    ci-lo-x    down
    Commit    enabled    set    ${default}/interfaces/interface[id=ci-lo-x]/config/enabled    true
    Wait Until Keyword Succeeds    15s    1s    Interface Admin Should Be    ${up1}    ci-lo-x    up
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    ${EMPTY}    10.77.0.1/32    2001:db8:77::1/128
    Nothing Was Refused Or Repaired

An MTU Set On A Live Interface Is The Device's And VPP's
    Commit    mtu    set    ${default}/interfaces/interface[id=ci-lo-x]/config/mtu    1400
    Wait Until Keyword Succeeds    15s    1s    Interface MTU Should Be    ${up1}    ci-lo-x    1400
    Nothing Was Refused Or Repaired

# --- Its network instance ---

A VRF Created By One Commit Is A Device On Every Member
    Commit    a vrf    set    ${blue}/config    {"name":"blue","type":"L3VRF"}
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up1}    blue    present
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up2}    blue    present
    Nothing Was Refused Or Repaired

An Addressed Interface Moved Into The VRF Keeps Its Addresses There
    [Documentation]    The move an operator makes: the interface deleted
    ...    from one instance and created in the other, one commit. VPP
    ...    refuses to rebind an addressed interface, so the driver
    ...    strips, rebinds and re-adds; the device joins the VRF device
    ...    and holds the same addresses.
    Commit    into blue
    ...    delete    ${default}/interfaces/interface[id=ci-lo-x]
    ...    set    ${blue}/interfaces/interface[id=ci-lo-x]/config    ${lo-x}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    blue    10.77.0.1/32    2001:db8:77::1/128
    Nothing Was Refused Or Repaired

And Moved Back To The Default Instance
    Commit    back to default
    ...    delete    ${blue}/interfaces/interface[id=ci-lo-x]
    ...    set    ${default}/interfaces/interface[id=ci-lo-x]/config    ${lo-x}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    ${EMPTY}    10.77.0.1/32    2001:db8:77::1/128
    Nothing Was Refused Or Repaired

A VRF Removed With An Interface In It Takes Both And Leaves Nothing
    [Documentation]    osvbng #751: the Vrf is shard-wide and the
    ...    interface a user plane's, two batches, and the Vrf's deletion
    ...    went first. The user plane refused it and kept the VRF until
    ...    the CP's audit sent it again.
    Commit    into blue again
    ...    delete    ${default}/interfaces/interface[id=ci-lo-x]
    ...    set    ${blue}/interfaces/interface[id=ci-lo-x]/config    ${lo-x}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    blue    10.77.0.1/32    2001:db8:77::1/128
    Commit    blue and everything in it    delete    ${blue}
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up1}    ci-lo-x    absent
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up1}    blue    absent
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up2}    blue    absent
    Nothing Was Refused Or Repaired

# --- Removal and return ---

An Interface Deleted Leaves No Device And Returns With Another Address
    [Documentation]    ADR 0120 point 11: the device follows its entity.
    ...    Re-created under the same id with another address, it holds
    ...    that address and none of the one before.
    Commit    a loopback again    set    ${default}/interfaces/interface[id=ci-lo-x]/config    ${lo-x}
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up1}    ci-lo-x    present
    Commit    gone    delete    ${default}/interfaces/interface[id=ci-lo-x]
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up1}    ci-lo-x    absent
    Commit    back with another address
    ...    set    ${default}/interfaces/interface[id=ci-lo-x]/config    {"id":"ci-lo-x","user-plane":"up-lab-1","type":"LOOPBACK","ipv4-address":["10.78.0.1/32"]}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-lo-x    ${EMPTY}    10.78.0.1/32
    Nothing Was Refused Or Repaired

A VLAN Uplink Added To A Live Port And Removed Leaves The Port's Own
    [Documentation]    The vlan's device is a VLAN on the tap of the
    ...    port's untagged uplink, which runs OSPF to the core: the
    ...    vlan comes and goes and the adjacency is the one of before.
    Commit    a vlan uplink
    ...    set    ${default}/interfaces/interface[id=ci-core-v]/config    {"id":"ci-core-v","user-plane":"up-lab-1","type":"UPLINK","port":"core0","vlan":77,"ipv4-address":["10.200.77.1/30"]}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up1}    ci-core-v    ${EMPTY}    10.200.77.1/30
    Commit    the vlan uplink gone    delete    ${default}/interfaces/interface[id=ci-core-v]
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up1}    ci-core-v    absent
    Device Should Be    ${up1}    ci-core-1    present
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Nothing Was Refused Or Repaired

An Untagged Uplink Moved Into A VRF That Is Then Deleted Is Back In The Default Table
    [Documentation]    osvbng #1080: an untagged uplink is its port's
    ...    own interface in VPP. Moved into an instance, then back to
    ...    the default one in the commit that deletes the instance, the
    ...    kernel and the configuration were right and VPP kept the
    ...    port in the deleted instance's table: it answered pings and
    ...    carried nothing, with the audit clean. The port's addresses
    ...    in VPP name a table while it is in the instance and none
    ...    once it is back, and the member's OSPF neighbour returns.
    Commit    up2's uplink into green
    ...    delete    ${ospf-if-2}
    ...    delete    ${default}/interfaces/interface[id=ci-core-2]
    ...    set    ${green}/config    {"name":"green","type":"L3VRF"}
    ...    set    ${green}/interfaces/interface[id=ci-core-2g]/config    {"id":"ci-core-2g","user-plane":"up-lab-2","type":"UPLINK","port":"core0","ipv4-address":["10.100.2.1/24"]}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up2}    ci-core-2g    green    10.100.2.1/24
    ${table} =    VPP Table Of    ${up2}    ci-core-2g
    Should Not Be Equal    ${table}    default    the uplink in green is in VPP's default table
    ${phy} =    Paired VPP Interface    ${up2}    ci-core-2g
    Commit    green gone and the uplink back
    ...    delete    ${green}
    ...    set    ${default}/interfaces/interface[id=ci-core-2]/config    {"id":"ci-core-2","user-plane":"up-lab-2","type":"UPLINK","port":"core0","ipv4-address":["10.100.2.1/24"],"ipv6-address":["2001:db8:ffff:2::1/64"]}
    ...    set    ${ospf-if-2}/config    {"id":"ci-core-2","network-type":"POINT_TO_POINT","hello-interval":1,"dead-interval":4,"authentication-key":"ospf-md5","authentication-key-id":1}
    Wait Until Keyword Succeeds    15s    1s
    ...    Interface Should Hold    ${up2}    ci-core-2    ${EMPTY}    10.100.2.1/24    2001:db8:ffff:2::1/64
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up2}    green    absent
    ${table} =    VPP Table Of    ${up2}    ci-core-2
    Should Be Equal    ${table}    default    ${phy} stayed in the deleted instance's table
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Nothing Was Refused Or Repaired

A VRF Deleted Leaves No Table In VPP And No Vrf In FRR
    [Documentation]    osvbng #1075: an instance with a loopback that
    ...    holds a subnet and a BGP process, deleted in one commit. The
    ...    commit succeeded and the device went, and VPP kept the
    ...    instance's IPv4 table, locked by linux-cp for the loopback's
    ...    connected and broadcast routes, whose removal the kernel
    ...    does not announce; FRR kept a `vrf` node it refuses to drop
    ...    while the device exists. Neither is left now, on either
    ...    member.
    Commit    red with a subnet and bgp
    ...    set    ${red}    {"config":{"name":"red","type":"L3VRF"},"interfaces":{"interface":[{"config":{"id":"ci-lo-red","type":"LOOPBACK","ipv4-address":["192.168.123.1/24"],"ipv6-address":["2001:db8:123::1/64"]}}]},"protocols":{"protocol":[{"config":{"identifier":"BGP","name":"bgp"},"bgp":{"global":{"config":{"as":65000}},"user-planes":{"user-plane":[{"config":{"user-plane":"up-lab-1","router-id":"10.254.0.1"}},{"config":{"user-plane":"up-lab-2","router-id":"10.254.0.2"}}]},"address-families":{"address-family":[{"config":{"afi-safi":"IPV4_UNICAST","route-distinguisher":"65000:123","import-route-target":["65000:123"],"export-route-target":["65000:123"]}}]}}}]}}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up}    red    present
        Wait Until Keyword Succeeds    15s    1s    VPP Should Hold A Table For    ${up}    red    yes
        Wait Until Keyword Succeeds    15s    1s    FRR Should Hold The Vrf    ${up}    red    yes
    END
    Commit    red gone    delete    ${red}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up}    red    absent
        Wait Until Keyword Succeeds    15s    1s    VPP Should Hold A Table For    ${up}    red    no
        Wait Until Keyword Succeeds    15s    1s    FRR Should Hold The Vrf    ${up}    red    no
        ${refused} =    Count Log Lines    ${up}    "msg":"a vrf that left was not removed from FRR"
        Should Be Equal As Integers    ${refused}    0    ${up} was refused the removal of a vrf that left
    END
    Nothing Was Refused Or Repaired

A VRF Of A Long Name Keeps It, On A Device Named For Its Table
    [Documentation]    osvbng #1097: Linux holds a device's name to 15
    ...    bytes, and 1.3.1 refused an L3VRF whose name was longer. The
    ...    instance keeps its name: VPP's tables carry it, and each
    ...    member makes the kernel's VRF device under a name of its own
    ...    table with the instance's name as its alias, which is the
    ...    name FRR runs the instance's BGP under. A VPP killed on one
    ...    member comes back to the same device and table. Deleted, it
    ...    leaves nothing on either member.
    Commit    a vrf of a long name with a subnet and bgp
    ...    set    ${long}    {"config":{"name":"${long-name}","type":"L3VRF"},"interfaces":{"interface":[{"config":{"id":"ci-lo-long","type":"LOOPBACK","ipv4-address":["192.168.124.1/24"]}}]},"protocols":{"protocol":[{"config":{"identifier":"BGP","name":"bgp"},"bgp":{"global":{"config":{"as":65000}},"user-planes":{"user-plane":[{"config":{"user-plane":"up-lab-1","router-id":"10.254.0.1"}},{"config":{"user-plane":"up-lab-2","router-id":"10.254.0.2"}}]},"address-families":{"address-family":[{"config":{"afi-safi":"IPV4_UNICAST","route-distinguisher":"65000:124","import-route-target":["65000:124"],"export-route-target":["65000:124"]}}]}}}]}}
    FOR    ${up}    IN    ${up1}    ${up2}
        ${device} =    Wait Until Keyword Succeeds    15s    1s    Device Of The Vrf    ${up}    ${long-name}
        Device Should Be    ${up}    ${long-name}    absent
        Wait Until Keyword Succeeds    15s    1s    VPP Should Hold A Table For    ${up}    ${long-name}    yes
        Wait Until Keyword Succeeds    15s    1s    FRR Should Hold The Vrf    ${up}    ${device}    yes
        Wait Until Keyword Succeeds    15s    1s    Device Should Be In The Vrf    ${up}    ci-lo-long    ${device}
        ${conf} =    Docker Exec Should Succeed    ${up}    vtysh -c "show running-config"
        Should Contain    ${conf}    router bgp 65000 vrf ${device}    FRR on ${up} runs no BGP in ${device}
        Should Not Contain    ${conf}    ${long-name}    FRR on ${up} was given the instance's name
    END
    ${before} =    Device Of The Vrf    ${up1}    ${long-name}
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait Until Keyword Succeeds    15s    1s    VPP Should Hold A Table For    ${up1}    ${long-name}    yes
    ${after} =    Device Of The Vrf    ${up1}    ${long-name}
    Should Be Equal    ${after}    ${before}    the instance's device changed with the VPP life
    Wait Until Keyword Succeeds    15s    1s    Device Should Be In The Vrf    ${up1}    ci-lo-long    ${before}
    ${devices} =    Create Dictionary
    FOR    ${up}    IN    ${up1}    ${up2}
        ${device} =    Device Of The Vrf    ${up}    ${long-name}
        Set To Dictionary    ${devices}    ${up}=${device}
    END
    Commit    the vrf of a long name gone    delete    ${long}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up}    ${devices}[${up}]    absent
        Wait Until Keyword Succeeds    15s    1s    VPP Should Hold A Table For    ${up}    ${long-name}    no
        Wait Until Keyword Succeeds    15s    1s    FRR Should Hold The Vrf    ${up}    ${devices}[${up}]    no
    END
    Nothing Was Refused Or Repaired

# --- What a commit refuses ---

A Commit That Breaks A Dependency Is Refused Whole
    [Documentation]    Each names what it would break and changes
    ...    nothing: an interface in an instance that has no type, the
    ...    loopback the circuits borrow their address from, the port an
    ...    uplink rides.
    Refused    mandatory leaf missing
    ...    set    /network-instances/network-instance[name=ghost]/interfaces/interface[id=ci-lo-g]/config    {"id":"ci-lo-g","user-plane":"up-lab-1","type":"LOOPBACK"}
    Refused    is not a LOOPBACK under network-instances
    ...    delete    ${default}/interfaces/interface[id=ci-lo0]
    Refused    is not a port of user-plane
    ...    delete    /user-planes/user-plane[name=up-lab-1]/ports/port[name=core0]
    Device Should Be    ${up1}    ci-lo0    present
    Device Should Be    ${up1}    ci-core-1    present
    Nothing Was Refused Or Repaired

A Circuit Is Deleted Only When Its Going Is Acknowledged
    [Documentation]    ADR 0110 as amended (#808): deleting a circuit
    ...    ends its sessions, so the commit is entity-disruptive and
    ...    refused naming the circuit until the class is acknowledged.
    ...    Acknowledged, it leaves the group on both members, and it
    ...    comes back with no acknowledgement.
    ${circuit} =    Set Variable    /access/circuits/circuit[id=ac-dot1q]
    ${held}    ${adds}    ${removes}    ${announced}    ${active} =    SRG Lifetime Counters    ${cp}    up-lab-1
    Refused    ${circuit} (entity-disruptive: circuit ac-dot1q)    delete    ${circuit}
    Run CLI    ${cp}    configure
    Edit The Candidate    delete    ${circuit}
    Run CLI    ${cp}    commit    -acknowledge    entity-disruptive    -m    the circuit is gone
    ${left} =    Evaluate    ${held} - 1
    FOR    ${up}    IN    up-lab-1    up-lab-2
        Wait Until Keyword Succeeds    20s    1s    SRG Interfaces Should Be    ${cp}    ${up}    ${left}
    END
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    FOR    ${up}    IN    up-lab-1    up-lab-2
        Wait Until Keyword Succeeds    20s    1s    SRG Interfaces Should Be    ${cp}    ${up}    ${held}
    END
    Nothing Was Refused Or Repaired

The Members And The CP Agree At The End
    Commit    the suite's loopback gone    delete    ${default}/interfaces/interface[id=ci-lo-x]
    Wait Until Keyword Succeeds    15s    1s    Device Should Be    ${up1}    ci-lo-x    absent
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For OSPF Full Neighbors On Core    ${core}    2
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}
    Nothing Was Refused Or Repaired

*** Keywords ***
Deploy Reconfiguration Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Reconfiguration Lab
    Run Keyword And Ignore Error    Run CLI    ${cp}    discard
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    70-reconfiguration    ${cover-nodes}

Commit
    [Documentation]    One candidate, the edits given as the CLI takes
    ...    them (set <path> <value>, delete <path>), one commit.
    [Arguments]    ${message}    @{edits}
    Run CLI    ${cp}    configure
    Edit The Candidate    @{edits}
    Run CLI    ${cp}    commit    -m    ${message}

Refused
    [Documentation]    The same candidate's commit is refused with the
    ...    reason and the candidate dropped.
    [Arguments]    ${reason}    @{edits}
    Run CLI    ${cp}    configure
    Edit The Candidate    @{edits}
    ${result} =    CLI Result    ${cp}    commit    -m    a commit that must not land
    Run CLI    ${cp}    discard
    Should Be Equal As Integers    ${result.rc}    1    the commit landed: ${result.stdout}
    Should Contain    ${result.stderr}${result.stdout}    ${reason}

Edit The Candidate
    [Arguments]    @{edits}
    WHILE    len($edits) > 0
        ${verb} =    Remove From List    ${edits}    0
        ${path} =    Remove From List    ${edits}    0
        IF    $verb == 'set'
            ${value} =    Remove From List    ${edits}    0
            Run CLI    ${cp}    set    ${path}    ${value}
        ELSE
            Run CLI    ${cp}    delete    ${path}
        END
    END

Device JSON
    [Documentation]    One kernel device of the member's dataplane
    ...    namespace as `ip -j -d addr show` prints it, empty when the
    ...    device does not exist.
    [Arguments]    ${up}    ${device}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${up} ip -n dataplane -j -d addr show dev ${device} 2>/dev/null
    ${links} =    Evaluate    json.loads($out) if $rc == 0 and $out.strip() else []    modules=json
    RETURN    ${links}

Device Should Be
    [Arguments]    ${up}    ${device}    ${presence}
    ${links} =    Device JSON    ${up}    ${device}
    ${there} =    Evaluate    'present' if $links else 'absent'
    Should Be Equal    ${there}    ${presence}    ${device} on ${up}

Paired VPP Interface
    [Documentation]    The VPP interface linux-cp pairs with the device.
    [Arguments]    ${up}    ${device}
    ${out} =    Execute VPP Command    ${up}    show lcp
    ${m} =    Get Regexp Matches    ${out}    (?m)^itf-pair: \\[\\d+\\] (\\S+) \\S+ ${device} \\d+    1
    Length Should Be    ${m}    1    ${up} has no linux-cp pair for ${device}: ${out}
    RETURN    ${m}[0]

Interface Should Hold
    [Documentation]    The device and its VPP interface hold exactly the
    ...    addresses given, the device enslaved to the VRF device given
    ...    (empty for none). Of the device, the addresses someone put
    ...    there: the kernel's own link-local one is not counted.
    [Arguments]    ${up}    ${device}    ${vrf}    @{addresses}
    ${links} =    Device JSON    ${up}    ${device}
    Should Not Be Empty    ${links}    ${up} has no device ${device}
    ${kernel} =    Evaluate    sorted(a['local'] + '/' + str(a['prefixlen']) for a in $links[0].get('addr_info', []) if a.get('scope') != 'link' and not a.get('dynamic'))
    ${want} =    Evaluate    sorted($addresses)
    Should Be Equal    ${kernel}    ${want}    ${device}'s addresses in ${up}'s kernel
    ${master} =    Evaluate    $links[0].get('master', '')
    Should Be Equal    ${master}    ${vrf}    ${device}'s VRF device on ${up}
    ${phy} =    Paired VPP Interface    ${up}    ${device}
    ${out} =    Execute VPP Command    ${up}    show int addr
    ${vpp} =    Evaluate    sorted((lambda block: re.findall(r'L3 (\\S+)', block.group(1)) if block else [])(re.search(r'(?ms)^' + re.escape($phy) + r' \\(\\w+\\):\\n(.*?)(?=^\\S|\\Z)', $out)))    modules=re
    Should Be Equal    ${vpp}    ${want}    ${phy}'s addresses in ${up}'s VPP (the pair of ${device})

VPP Table Of
    [Documentation]    The table VPP holds the device's paired
    ...    interface's IPv4 addresses in: `default`, or the table id
    ...    `show int addr` prints beside an address outside it.
    [Arguments]    ${up}    ${device}
    ${phy} =    Paired VPP Interface    ${up}    ${device}
    ${out} =    Execute VPP Command    ${up}    show int addr
    ${table} =    Evaluate    (lambda block: (lambda m: m.group(1) if m else 'default')(re.search(r'ip4 table-id (\\d+)', block.group(1))) if block else 'no interface')(re.search(r'(?ms)^' + re.escape($phy) + r' \\(\\w+\\):\\n(.*?)(?=^\\S|\\Z)', $out))    modules=re
    RETURN    ${table}

VPP Should Hold A Table For
    [Documentation]    VPP's IPv4 and IPv6 tables of an instance, both
    ...    there or both gone.
    [Arguments]    ${up}    ${instance}    ${held}
    ${v4} =    Execute VPP Command    ${up}    show ip table
    ${v6} =    Execute VPP Command    ${up}    show ip6 table
    IF    $held == 'yes'
        Should Contain    ${v4}    osvbng:vrf:${instance}
        Should Contain    ${v6}    osvbng:vrf:${instance}
    ELSE
        Should Not Contain    ${v4}    osvbng:vrf:${instance}    ${up} still holds the IPv4 table of ${instance}: ${v4}
        Should Not Contain    ${v6}    osvbng:vrf:${instance}    ${up} still holds the IPv6 table of ${instance}: ${v6}
    END

Device Of The Vrf
    [Documentation]    The member's kernel VRF device of an instance
    ...    whose name Linux cannot hold: the one whose alias is the
    ...    instance's name. Its name is `_vrf` and the number of the
    ...    table it was made with.
    [Arguments]    ${up}    ${instance}
    ${out} =    Docker Exec Should Succeed    ${up}    ip -n dataplane -j -d link show type vrf
    ${found} =    Evaluate    [(l['ifname'], l['linkinfo']['info_data']['table']) for l in json.loads($out) if l.get('ifalias') == $instance]    modules=json
    Length Should Be    ${found}    1    ${up} has no one vrf device with the alias ${instance}: ${out}
    Should Be Equal    ${found}[0][0]    _vrf${found}[0][1]    the device of ${instance} on ${up} is not named for its table
    RETURN    ${found}[0][0]

Device Should Be In The Vrf
    [Arguments]    ${up}    ${device}    ${vrf}
    ${links} =    Device JSON    ${up}    ${device}
    Length Should Be    ${links}    1    ${device} on ${up}
    Should Be Equal    ${links}[0][master]    ${vrf}    ${device} on ${up} is not in ${vrf}

FRR Should Hold The Vrf
    [Documentation]    FRR's own list of VRFs and its running
    ...    configuration, which keeps a `vrf` node apart from the
    ...    kernel's device.
    [Arguments]    ${up}    ${instance}    ${held}
    ${vrfs} =    Docker Exec Should Succeed    ${up}    vtysh -c "show vrf"
    ${conf} =    Docker Exec Should Succeed    ${up}    vtysh -c "show running-config"
    IF    $held == 'yes'
        Should Contain    ${vrfs}    vrf ${instance}${SPACE}
    ELSE
        Should Not Contain    ${vrfs}    vrf ${instance}${SPACE}    FRR on ${up} still lists ${instance}: ${vrfs}
        Should Not Match Regexp    ${conf}    (?m)^vrf ${instance}$    FRR on ${up} still configures ${instance}
    END

Interface Admin Should Be
    [Arguments]    ${up}    ${device}    ${state}
    ${links} =    Device JSON    ${up}    ${device}
    Should Not Be Empty    ${links}    ${up} has no device ${device}
    ${kernel} =    Evaluate    'up' if 'UP' in $links[0]['flags'] else 'down'
    Should Be Equal    ${kernel}    ${state}    ${device} in ${up}'s kernel
    ${phy} =    Paired VPP Interface    ${up}    ${device}
    ${out} =    Execute VPP Command    ${up}    show int addr
    # VPP prints an interface that is down as "dn".
    ${vpp} =    Get Regexp Matches    ${out}    (?m)^${phy} \\((\\w+)\\):    1
    ${vpp} =    Set Variable If    '${vpp}[0]' == 'dn'    down    ${vpp}[0]
    Should Be Equal    ${vpp}    ${state}    ${phy} in ${up}'s VPP (the pair of ${device})

Interface MTU Should Be
    [Arguments]    ${up}    ${device}    ${mtu}
    ${links} =    Device JSON    ${up}    ${device}
    Should Not Be Empty    ${links}    ${up} has no device ${device}
    Should Be Equal As Integers    ${links}[0][mtu]    ${mtu}    ${device} in ${up}'s kernel
    ${phy} =    Paired VPP Interface    ${up}    ${device}
    ${out} =    Execute VPP Command    ${up}    show int ${phy}
    Should Match Regexp    ${out}    (?m)^${phy}\\s+\\d+\\s+\\w+\\s+${mtu}/    ${phy} in ${up}'s VPP

Mark The Logs
    [Documentation]    Where the members' error lines and the CP's audit
    ...    mismatches stand now; Nothing Was Refused Or Repaired counts
    ...    from here.
    ${e1} =    Count Log Lines    ${up1}    "level":"ERROR"
    ${e2} =    Count Log Lines    ${up2}    "level":"ERROR"
    ${m} =    Count Log Lines    ${cp}    "msg":"audit mismatch
    Set Suite Variable    ${errors-up1}    ${e1}
    Set Suite Variable    ${errors-up2}    ${e2}
    Set Suite Variable    ${mismatches}    ${m}

Nothing Was Refused Or Repaired
    [Documentation]    No member logged an error applying the commits
    ...    since the mark, and the CP's audit found neither apart from
    ...    it: a change the user plane refused and the audit repaired
    ...    later reads as applied to every other check.
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    ${e1} =    Count Log Lines    ${up1}    "level":"ERROR"
    ${e2} =    Count Log Lines    ${up2}    "level":"ERROR"
    ${m} =    Count Log Lines    ${cp}    "msg":"audit mismatch
    Should Be Equal As Integers    ${e1}    ${errors-up1}    up1 logged an error applying a commit
    Should Be Equal As Integers    ${e2}    ${errors-up2}    up2 logged an error applying a commit
    Should Be Equal As Integers    ${m}    ${mismatches}    the CP's audit found a member apart from it
