# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       What the L3VPN suites (tests/25, 68) read of a member
...                 that is a provider edge: the per-VRF VPN labels in
...                 VPP's MPLS table (osvbng-vpp patch 0005) and the
...                 demux node's counters. A suite names its VRF in
...                 ${vrf} and the node in ${demux-node}.
Library             Collections
Library             String
Resource            common.robot
Resource            osvbng.robot

*** Keywords ***
MPLS FIB Holds VRF Demuxes
    [Documentation]    VPP's MPLS table has ${count} end-of-stack
    ...    entries whose DPO is the demux of osvbng-vpp's patch 0005, each
    ...    printed with VPP's ip4 and ip6 pipe-mode dispositions over a
    ...    lookup in the VRF's table of that family (the table's name
    ...    carries the contract id); only a VPN label has one: the
    ...    explicit-null specials look up in the interface's table and a
    ...    transport label is an adjacency.
    [Arguments]    ${up}    ${count}
    ${fib} =    MPLS FIB    ${up}
    # An entry prints its path and its forwarding chain, each with the
    # same DPO, so the demuxes are counted by index.
    ${demux} =    Get Regexp Matches    ${fib}    mpls-vrf-demux:\\[(\\d+)\\]:\\[table \\d+, family by version\\]    1
    ${demux} =    Evaluate    sorted(set($demux))
    Length Should Be    ${demux}    ${count}    ${up}'s MPLS table holds the VRF demuxes ${demux}, want ${count}: ${fib}
    ${ip4} =    Get Regexp Matches    ${fib}    mpls-vrf-demux:\\[(\\d+)\\][^\\n]*\\n\\s+ip4: \\[@\\d+\\]: mpls-disposition:\\[\\d+\\]:\\[ip4, pipe\\]\\s+\\[@\\d+\\]: dst-address,unicast lookup in osvbng:vrf:${vrf}    1
    ${ip6} =    Get Regexp Matches    ${fib}    mpls-vrf-demux:\\[(\\d+)\\][^\\n]*(?:\\n[^\\n]*){2}\\n\\s+ip6: \\[@\\d+\\]: mpls-disposition:\\[\\d+\\]:\\[ip6, pipe\\]\\s+\\[@\\d+\\]: dst-address,unicast lookup in osvbng:vrf:${vrf}    1
    ${ip4} =    Evaluate    sorted(set($ip4))
    ${ip6} =    Evaluate    sorted(set($ip6))
    Should Be Equal    ${ip4}    ${demux}    ${up}'s demuxes do not each look IPv4 up in the VRF's table: ${fib}
    Should Be Equal    ${ip6}    ${demux}    ${up}'s demuxes do not each look IPv6 up in the VRF's table: ${fib}

Demux Dispatched Both Families
    [Documentation]    The demux node handed payloads of both families
    ...    to their dispositions; ipv6=${False} for a suite whose VRF
    ...    carries IPv4 alone.
    [Arguments]    ${up}    ${ipv6}=${True}
    ${n4} =    VPP Node Counter    ${up}    ${demux-node}    ipv4 payloads
    ${n6} =    VPP Node Counter    ${up}    ${demux-node}    ipv6 payloads
    Should Be True    ${n4} > 0    ${up}'s demux dispatched ${n4} IPv4 payloads
    IF    ${ipv6}
        Should Be True    ${n6} > 0    ${up}'s demux dispatched ${n6} IPv6 payloads
    END
