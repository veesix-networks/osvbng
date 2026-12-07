# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 28-northbound-api-tls as the gNMI listener's suite (vbng #380;
research/gnmi-listener.md GL-1 to GL-8, GL-11, GL-19, GL-22): a CP
serving TLS with the phase 1 user store off its loopback, read with
gnmic and with the product's own CLI from a client on the management
network. What v0 proved is proven again in gNMI's terms: a password
user and a token accepted, a Subscribe with its credentials, the
session at TLS 1.3 with a client held to 1.1 refused, plaintext off
loopback refused, no credentials, a wrong password, a wrong token and
an untrusted CA at the client refused, and the username-only form of
gNMI 3.1 refused where no client certificate authenticated the
connection. A second CP behind a client CA refuses a client without a
certificate or with another CA's at the handshake, accepts the
bundle's, and then authorizes the username alone, for gnmic and for
the CLI with -cert, -key and -user. Every refusal the CP judged is on
its audit line, with the username attempted and never the secret.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot

Suite Setup         Deploy TLS Lab
Suite Teardown      Destroy TLS Lab

*** Variables ***
${lab-name}         osvbng-gnmi-tls
${lab-file}         ${CURDIR}/26-gnmi-tls.clab.yml
${cp}               clab-${lab-name}-cp
${cp2}              clab-${lab-name}-cp2
${cover-nodes}      cp cp2
${tls}              ${CURDIR}/config/tls
${cp-addr}          172.31.100.10:9339
${cp2-addr}         172.31.100.11:9339
${path}             /system/components
@{server-tls}       --tls-ca    /tls/ca.pem    --tls-server-name    osvbng-cp
@{client-cert}      --tls-cert    /tls/client.pem    --tls-key    /tls/client.key
@{cli-tls}          -ca    /tls/ca.pem    -server-name    osvbng-cp

*** Test Cases ***
The Listeners Serve TLS Off Loopback
    [Documentation]    GL-1: both CPs bound the listener on every address
    ...    with TLS; the plaintext dev exception is not in play.
    Wait For Log Line    ${cp}    "msg":"gnmi serving","listen":"[::]:9339","tls":true
    Wait For Log Line    ${cp2}    "msg":"gnmi serving","listen":"[::]:9339","tls":true

A Password User Reads Through TLS
    [Documentation]    GL-4, GL-5: username and password in the metadata,
    ...    authenticated against the user store; the components tree
    ...    answers.
    ${out} =    gnmic Should Answer    ${tls}    -a    ${cp-addr}    @{server-tls}    -u    lab    -p    lab-password    get    --type    state    --path    ${path}    -e    json_ietf
    Should Contain    ${out}    applied-generation

A Token Reads Through TLS
    [Documentation]    The bearer token names its principal (the
    ...    authorization metadata key).
    ${out} =    gnmic Should Answer    ${tls}    -a    ${cp-addr}    @{server-tls}    --token    lab-token    get    --type    state    --path    ${path}    -e    json_ietf
    Should Contain    ${out}    applied-generation

A Subscribe Carries Its Credentials Once
    [Documentation]    GL-11: the stream is authenticated by the metadata
    ...    of the Subscribe RPC and its messages flow after; a Subscribe
    ...    without credentials is refused.
    ${out} =    gnmic Should Answer    ${tls}    -a    ${cp-addr}    @{server-tls}    -u    lab    -p    lab-password    subscribe    --mode    once    --path    ${path}    -e    json_ietf    --format    json
    Should Contain    ${out}    applied-generation
    # gnmic's exit code for a refused subscribe is not stable (0 once in
    # a sweep with the error on stderr), so the refusal is read where
    # the CP judged it: its audit line, and no data in the answer.
    ${before} =    Count Log Lines    ${cp}    "msg":"gnmi refused","rpc":"Subscribe"
    ${result} =    gnmic    ${tls}    -a    ${cp-addr}    @{server-tls}    subscribe    --mode    once    --path    ${path}    -e    json_ietf    --format    json
    Should Not Contain    ${result.stdout}    applied-generation    a Subscribe without credentials was answered
    ${after} =    Count Log Lines    ${cp}    "msg":"gnmi refused","rpc":"Subscribe"
    Should Be Equal As Integers    ${after}    ${${before} + 1}    the Subscribe without credentials was not refused on the audit line

The Session Negotiates TLS 1.3 And A Client Held To 1.1 Is Refused
    [Documentation]    GL-2: the floor is 1.2 (gNMI 3.1's SHOULD; grpc-go's
    ...    own), a modern client gets 1.3, a client that offers at most
    ...    1.1 gets no session.
    # grep -a: s_client prints what the server sends after the handshake,
    # and the CP's HTTP/2 SETTINGS frame holds NUL bytes. When it arrives
    # before s_client closes, grep without -a calls the input binary and
    # prints no line (the nightly of 2026-12-04).
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    openssl s_client -connect ${cp-addr} -servername osvbng-cp -CAfile ${tls}/ca.pem -alpn h2 </dev/null 2>/dev/null | grep -aE '^(New|Protocol)'
    Should Contain    ${out}    TLSv1.3    the handshake with the CP: ${out}
    gnmic Should Be Refused    ${tls}    ${EMPTY}    -a    ${cp-addr}    @{server-tls}    --tls-max-version    1.1    -u    lab    -p    lab-password    get    --type    state    --path    ${path}

Plaintext Off Loopback Is Refused
    [Documentation]    GL-1: no fallback to an unencrypted session; a
    ...    plaintext client gets no answer from the TLS listener.
    gnmic Should Be Refused    ${tls}    ${EMPTY}    -a    ${cp-addr}    --insecure    -u    lab    -p    lab-password    get    --type    state    --path    ${path}

No Credentials Is Refused
    [Documentation]    GL-4: TLS alone names nobody; Unauthenticated
    ...    (gNMI 3.4.7).
    gnmic Should Be Refused    ${tls}    Unauthenticated    -a    ${cp-addr}    @{server-tls}    get    --type    state    --path    ${path}

A Wrong Password Is Refused
    [Documentation]    GL-5.
    gnmic Should Be Refused    ${tls}    Unauthenticated    -a    ${cp-addr}    @{server-tls}    -u    lab    -p    not-the-password    get    --type    state    --path    ${path}

A Wrong Token Is Refused
    gnmic Should Be Refused    ${tls}    Unauthenticated    -a    ${cp-addr}    @{server-tls}    --token    not-the-token    get    --type    state    --path    ${path}

An Untrusted CA At The Client Is Refused
    [Documentation]    GL-3, the client's half: a client trusting another
    ...    CA does not verify the CP's certificate and never sends.
    gnmic Should Be Refused    ${tls}    ${EMPTY}    -a    ${cp-addr}    --tls-ca    /tls/other-ca.pem    --tls-server-name    osvbng-cp    -u    lab    -p    lab-password    get    --type    state    --path    ${path}

A Username Alone Is Refused Without A Client Certificate
    [Documentation]    GL-6: gNMI 3.1's username-only form presumes the
    ...    connection authenticated the client; on the server-only
    ...    listener it is the bypass and is refused by name.
    gnmic Should Be Refused    ${tls}    client certificate    -a    ${cp-addr}    @{server-tls}    -u    lab    get    --type    state    --path    ${path}

The CLI Reads Over TLS With A Token
    [Documentation]    GL-19: the product's own client against the same
    ...    listener, the token from a file.
    ${out} =    CLI Should Answer    ${cp}    -addr    ${cp-addr}    @{cli-tls}    -token-file    /tls/token.controller    show    components
    Should Contain    ${out}    applied-generation
    CLI Should Be Refused    ${cp}    Unauthenticated    -addr    ${cp-addr}    @{cli-tls}    -token-file    /tls/token.wrong    show    components
    CLI Should Be Refused    ${cp}    a token needs TLS    -addr    127.0.0.1:9339    -token-file    /tls/token.controller    show    components

Every Refusal Is On The Audit Line Without The Secret
    [Documentation]    GL-22: each refusal the CP judged (not the
    ...    handshake failures, which never reach it) names the RPC, the
    ...    outcome, the username attempted and the peer; the password
    ...    and the token are never logged.
    ${refused} =    Count Log Lines    ${cp}    "msg":"gnmi refused"
    Should Be True    ${refused} >= 6    ${refused} refusals on the audit line
    ${named} =    Count Log Lines    ${cp}    "msg":"gnmi refused"    "username":"lab"
    Should Be True    ${named} >= 2    ${named} refusals name the username attempted
    ${leaked} =    Count Log Lines    ${cp}    lab-password
    Should Be Equal As Integers    ${leaked}    0    the password is in the CP's log
    ${leaked} =    Count Log Lines    ${cp}    not-the-token
    Should Be Equal As Integers    ${leaked}    0    a token is in the CP's log

A Client Without A Certificate Is Refused At The Handshake
    [Documentation]    GL-3, GL-7: behind the client CA the handshake
    ...    needs a certificate the bundle covers; a password alone is
    ...    never asked.
    gnmic Should Be Refused    ${tls}    ${EMPTY}    -a    ${cp2-addr}    @{server-tls}    -u    lab    -p    lab-password    get    --type    state    --path    ${path}

Another CA's Client Certificate Is Refused
    gnmic Should Be Refused    ${tls}    ${EMPTY}    -a    ${cp2-addr}    @{server-tls}    --tls-cert    /tls/other-client.pem    --tls-key    /tls/other-client.key    -u    lab    -p    lab-password    get    --type    state    --path    ${path}

The Bundle's Certificate Authorizes A Username Alone
    [Documentation]    GL-6, GL-8: the certificate authenticates the
    ...    connection, the metadata names the principal; the password is
    ...    still checked when given.
    ${out} =    gnmic Should Answer    ${tls}    -a    ${cp2-addr}    @{server-tls}    @{client-cert}    -u    lab    get    --type    state    --path    ${path}    -e    json_ietf
    Should Contain    ${out}    applied-generation
    gnmic Should Be Refused    ${tls}    Unauthenticated    -a    ${cp2-addr}    @{server-tls}    @{client-cert}    -u    lab    -p    not-the-password    get    --type    state    --path    ${path}
    gnmic Should Be Refused    ${tls}    Unauthenticated    -a    ${cp2-addr}    @{server-tls}    @{client-cert}    get    --type    state    --path    ${path}

The CLI Presents Its Certificate And Names Its User
    [Documentation]    GL-19 under the client CA: -cert and -key for the
    ...    handshake, -user for the principal; without the pair the
    ...    handshake refuses it.
    ${out} =    CLI Should Answer    ${cp2}    -addr    ${cp2-addr}    @{cli-tls}    -cert    /tls/client.pem    -key    /tls/client.key    -user    lab    show    components
    Should Contain    ${out}    applied-generation
    ${result} =    CLI Result    ${cp2}    -addr    ${cp2-addr}    @{cli-tls}    -user    lab    show    components
    Should Be Equal As Integers    ${result.rc}    1    the CLI reached the client-CA listener with no certificate: ${result.stdout}

*** Keywords ***
Deploy TLS Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Reset Coverage    ${cover-nodes}
    Run And Return Rc And Output    sudo rm -rf /tmp/osvbng-lab/cp2-data && sudo mkdir -p /tmp/osvbng-lab/cp2-data
    ${result} =    Run Process    ${CURDIR}/../lib/lab-certs.sh    ${tls}    172.31.100.10    172.31.100.11
    Should Be Equal As Integers    ${result.rc}    0    certificates: ${result.stdout} ${result.stderr}
    Create File    ${tls}/token.controller    lab-token\n
    Create File    ${tls}/token.wrong    not-the-token\n
    Deploy Topology    ${lab-file}

Destroy TLS Lab
    Destroy Topology    ${lab-file}    ${cp}    ${cp2}
    Harvest Coverage    26-gnmi-tls    ${cover-nodes}
