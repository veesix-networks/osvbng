# AAA

Every session is admitted by an AAA policy. The policy names who
answers the authentication (the local user store, a RADIUS server
group, an HTTP endpoint, or nobody), builds the username sent to it,
and names where accounting records go. Three modules hold this:
`osvbng-aaa` (policies and local users), `osvbng-radius` (server
groups, the dynamic authorization server for CoA and Disconnect) and
`osvbng-http-aaa` (HTTP endpoints). All three live under
`/subscriber-management/aaa`.

A subscriber profile selects the policy with its `aaa-policy` leaf
(see [subscriber profiles](subscriber-profiles.md)). A subscriber
profile without one refuses every admission: accepting everyone is a
policy you name (`ACCEPT_ALL`), never a default.

## The tree

Trimmed of `ro` state and of the `state` containers, which mirror
`config`; module prefixes dropped, and a leafref is written as
`leafref` without its target.

```
module: osvbng-aaa
  augment /subscriber-management/subscriber-profiles/subscriber-profile/config:
    +--rw aaa-policy?   leafref
  augment /subscriber-management:
    +--rw aaa
       +--rw policies
       |  +--rw policy* [name]
       |     +--rw config
       |     |  +--rw name?                     vt:name
       |     |  +--rw description?              string
       |     |  +--rw authentication-provider   identityref
       |     |  +--rw username-format           string
       |     +--rw radius            (osvbng-radius)
       |     |  +--rw config
       |     |     +--rw authentication-group?   leafref
       |     |     +--rw accounting-group?       leafref
       |     |     +--rw password?               string
       |     |     +--rw nas-port-type?          uint32
       |     |     +--rw nas-port-id-format?     string
       |     |     +--rw tunnel-link-records?    boolean
       |     +--rw http              (osvbng-http-aaa)
       |        +--rw config
       |           +--rw authentication-endpoint?   leafref
       |           +--rw accounting-endpoint?       leafref
       +--rw users
       |  +--rw user* [username]
       |     +--rw config
       |        +--rw username?                 string
       |        +--rw description?              string
       |        +--rw enabled?                  boolean
       |        +--rw service-profile?          leafref
       |        +--rw ipv4-address?             vt:ipv4-address
       |        +--rw ipv4-pool?                leafref
       |        +--rw ipv4-netmask?             vt:ipv4-address
       |        +--rw dns-server*               vt:ipv4-address
       |        +--rw ipv6-address?             vt:ipv6-address
       |        +--rw ipv6-pool?                leafref
       |        +--rw delegated-prefix?         vt:ipv6-prefix
       |        +--rw pd-pool?                  leafref
       |        +--rw slaac-prefix?             vt:ipv6-prefix
       |        +--rw slaac-pool?               leafref
       |        +--rw ipv6-dns-server*          vt:ipv6-address
       |        +--rw password?                 string
       |        +--rw osvbng-l2tp:tunnel-set?   leafref
       +--rw radius              (osvbng-radius)
       |  +--rw dynamic-authorization
       |  |  +--rw config
       |  |  |  +--rw enabled?                   boolean
       |  |  |  +--rw listen-address?            vt:ipv4-address
       |  |  |  +--rw bind-interface?            vt:device-name
       |  |  |  +--rw port?                      uint16
       |  |  |  +--rw replay-window?             uint32
       |  |  |  +--rw require-event-timestamp?   boolean
       |  |  +--rw clients
       |  |     +--rw client* [address]
       |  |        +--rw config
       |  |           +--rw address?                         vt:ipv4-address
       |  |           +--rw secret-key                       string
       |  |           +--rw server-group                     leafref
       |  |           +--rw require-message-authenticator?   boolean
       |  +--rw dictionary
       |  |  +--rw attribute* [name]
       |  |     +--rw config
       |  |        +--rw name?          vt:name
       |  |        +--rw vendor-id      uint32
       |  |        +--rw vendor-type    uint8
       |  |        +--rw format?        enumeration
       |  +--rw attribute-maps
       |  |  +--rw attribute-map* [name]
       |  |     +--rw config
       |  |     |  +--rw name?          vt:name
       |  |     |  +--rw description?   string
       |  |     +--rw rules
       |  |        +--rw rule* [id]
       |  |           +--rw config
       |  |              +--rw id?          uint32
       |  |              +--rw direction    enumeration
       |  |              +--rw attribute    leafref
       |  |              +--rw prefix?      string
       |  |              +--rw target?      enumeration
       |  |              +--rw unit?        enumeration
       |  |              +--rw value?       string
       |  +--rw server-groups
       |     +--rw server-group* [name]
       |        +--rw config
       |        |  +--rw name?                            vt:name
       |        |  +--rw description?                     string
       |        |  +--rw nas-identifier                   string
       |        |  +--rw dead-time?                       uint32
       |        |  +--rw require-message-authenticator?   boolean
       |        |  +--rw attribute-map?                   leafref
       |        +--rw servers
       |           +--rw server* [address]
       |              +--rw config
       |                 +--rw address?               vt:ipv4-address
       |                 +--rw description?           string
       |                 +--rw auth-port?             uint16
       |                 +--rw acct-port?             uint16
       |                 +--rw secret-key             string
       |                 +--rw source-address?        vt:ipv4-address
       |                 +--rw bind-interface?        vt:device-name
       |                 +--rw timeout?               uint32
       |                 +--rw retransmit-attempts?   uint32
       |                 +--rw status-server?         boolean
       +--rw http                (osvbng-http-aaa)
          +--rw endpoints
             +--rw endpoint* [name]
                +--rw config
                   +--rw name?                    vt:name
                   +--rw description?             string
                   +--rw url                      https-url
                   +--rw nas-identifier           string
                   +--rw timeout?                 uint32
                   +--rw dead-time?               uint32
                   +--rw source-address?          vt:ipv4-address
                   +--rw bind-interface?          vt:device-name
                   +--rw authentication-method?   enumeration
                   +--rw username?                string
                   +--rw password?                string
                   +--rw token?                   string
                   +--rw ca-certificate?          pem
                   +--rw client-certificate?      pem
                   +--rw client-key?              pem

module: osvbng-radius
  augment /subscriber-management/service-profiles/service-profile/config:
    +--rw acct-interim-interval?   uint32
```

## Policies

A policy is selected by name from a subscriber profile, whatever
protocol the session arrives by.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The name a subscriber profile selects. |
| `description` | string, 0..255 | - | Operator notes. |
| `authentication-provider` | `LOCAL`, `ACCEPT_ALL`, `RADIUS`, `HTTP` | mandatory | Who answers the Authenticate stage. |
| `username-format` | string, 1..255 | mandatory | The username template, below. |

The providers:

- `LOCAL`: the username must name an enabled user in `users`, whose
  attributes the session takes.
- `ACCEPT_ALL`: every username is accepted with no attributes; the
  subscriber profile's pool and service profile apply.
- `RADIUS`: an Access-Request to the policy's
  `radius/authentication-group`.
- `HTTP`: the authenticate document to the policy's
  `http/authentication-endpoint`.

### Username format

`username-format` is literal text and these variables:

| Variable | Value |
| --- | --- |
| `$circuit$` | The access circuit's id. |
| `$mac-address$` | The client MAC. |
| `$svlan$`, `$cvlan$` | The outer and inner tag ids; empty when the circuit has none. |
| `$circuit-id$`, `$remote-id$` | The Agent-Circuit-Id and Agent-Remote-Id the access node inserted (DHCP option 82 sub-options 1 and 2, rfc3046; the PPPoE vendor tags, rfc4679). |
| `$hostname$` | DHCP option 12 (rfc2132 3.14). |
| `$peer-id$` | The PAP Peer-ID or the CHAP Name; empty for DHCP. |

Text between two variables is a separator, written only when the
values on both sides rendered: `$svlan$.$cvlan$` is `300` on a
single-tagged circuit. Text before the first variable and after the
last is always kept. An unknown variable is refused at commit. A
template that renders to an empty username refuses the admission.

### RADIUS selections

Under `policy/radius/config`. Read when the provider is `RADIUS` or
an accounting group is named.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `authentication-group` | server group | - | The group Access-Requests go to. Required with `RADIUS`, refused with any other provider. |
| `accounting-group` | server group | - | The group Start, Interim-Update and Stop go to. Unset, no RADIUS accounting. Any provider except `ACCEPT_ALL` may account here; a `LOCAL` policy reports Acct-Authentic Local. |
| `password` | string, 1..255, sensitive | - | The User-Password of an IPoE admission, a template over the username-format variables. DHCP carries no credential and rfc2865 4.1 admits no Access-Request without one, so an IPoE admission under a RADIUS policy with this unset (or rendering empty) is refused and counted. PPPoE never reads it. |
| `nas-port-type` | uint32 | 15 (Ethernet) | NAS-Port-Type of every request (rfc2865 5.41). Any value is accepted, for example 33 for PPPoEoVLAN. |
| `nas-port-id-format` | string, 1..255 | `$circuit$:$svlan$.$cvlan$` | NAS-Port-Id of every request (rfc2869 5.17), rendered once at admission. The default renders `ac-1`, `ac-1:300` or `ac-1:100.7`. |
| `tunnel-link-records` | boolean | false | For a session through an L2TP tunnel (LAC or LNS), also send Tunnel-Link-Start and Tunnel-Link-Stop (rfc2867 3.4, 3.5) beside the Start and Stop. |

### HTTP selections

Under `policy/http/config`.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `authentication-endpoint` | endpoint | - | The endpoint the authenticate document goes to. Required with `HTTP`, refused with any other provider. |
| `accounting-endpoint` | endpoint | - | The endpoint the accounting documents go to. Any provider except `ACCEPT_ALL` may account here, so an HTTP policy may account to RADIUS and a RADIUS policy to HTTP. Refused beside `radius/accounting-group`: a session is accounted to one place. |

## Local users

`users/user` is the store the `LOCAL` provider answers from. The key
is compared whole with the username the policy built. Each leaf is
the local form of a RADIUS attribute, and applies ahead of the
subscriber profile's choice.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `username` | string, 1..253 | - | The username. |
| `description` | string | - | Operator notes. |
| `enabled` | boolean | true | A disabled user is refused at admission. Existing sessions are not touched. |
| `service-profile` | service profile | - | The service profile, ahead of the subscriber profile's. |
| `ipv4-address` | IPv4 address | - | A static address (Framed-IP-Address). It need not lie inside a pool. |
| `ipv4-pool` | IPv4 pool | - | The pool to allocate from (Framed-Pool). With a static address, the pool whose mask, DNS servers and network instance the address takes. |
| `ipv4-netmask` | IPv4 address | - | The mask of a static address (Framed-IP-Netmask). A static address with no mask here and no pool is refused at admission. |
| `dns-server` | IPv4 addresses, ordered | - | DNS servers, ahead of the pool's. |
| `ipv6-address` | IPv6 address | - | A static IA_NA address (Framed-IPv6-Address). |
| `ipv6-pool` | IPv6 pool | - | The IA_NA pool (Stateful-IPv6-Address-Pool). |
| `delegated-prefix` | IPv6 prefix | - | A static delegated prefix (Delegated-IPv6-Prefix). |
| `pd-pool` | PD pool | - | The IA_PD pool (Delegated-IPv6-Prefix-Pool). |
| `slaac-prefix` | IPv6 prefix | - | A static /64 the session is advertised for SLAAC (Framed-IPv6-Prefix). |
| `slaac-pool` | PD pool | - | A pd-pool of delegated length 64 the SLAAC prefix comes from (Framed-IPv6-Pool). |
| `ipv6-dns-server` | IPv6 addresses, ordered | - | DHCPv6 DNS servers, ahead of the profile's. |
| `password` | string, 1..255, sensitive | - | The PAP password and the CHAP secret. Unset, PAP is admitted whatever password the peer sent, and CHAP is refused since nothing can verify it. DHCP never reads it. Stored as given. |
| `tunnel-set` | L2TP tunnel set | - | Hand the session to an LNS through this tunnel set (see [L2TP](l2tp.md)). |

## RADIUS server groups

A server group is an ordered list of servers with one NAS identity.
Servers are tried in the order you list them: the first is primary,
the next is tried after the first runs out its retransmit schedule.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `server-group/config/name` | name | - | The name a policy selects. |
| `nas-identifier` | string, 1..253 | mandatory | NAS-Identifier of every Access-Request, Accounting-Request and Status-Server. It is the identity the server keys sessions by, since a CP's address is not stable across a failover. |
| `dead-time` | uint32, seconds | 30 | A server that answered nothing through a request's whole schedule, not that request nor any other, is skipped for this long. A request that goes unanswered while the server answers others fails by itself and is counted (`timeouts-while-answering`). The next real request after it is the probe, or a Status-Server when the server has `status-server` set. |
| `require-message-authenticator` | boolean | true | Discard an Access-Accept, Reject or Challenge with no Message-Authenticator (rfc2869 5.14, the Blast-RADIUS fix). A server older than FreeRADIUS 3.2.5 needs this false. |

Each server, under `servers/server`; a group has at least one:

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `address` | IPv4 address | - | The server. IPv4 only. |
| `auth-port` | uint16 | 1812 | Access-Request port. |
| `acct-port` | uint16 | 1813 | Accounting-Request port. |
| `secret-key` | string, sensitive | mandatory | The shared secret. Must not be empty; rfc2865 asks for at least 16 octets. |
| `source-address` | IPv4 address | - | The address the CP's socket binds, and the NAS-IP-Address every request carries. Unset, the kernel chooses and no NAS-IP-Address is sent. |
| `bind-interface` | device name | - | A network device of the CP's own namespace the socket is bound to (SO_BINDTODEVICE), typically a management VRF device. With a VRF device, `source-address` must be an address of that VRF. The device belongs to the CP host, not to a network instance of the configuration; a missing device is a socket error, counted and logged, and the next server is tried. |
| `timeout` | uint32, seconds, 1.. | 3 | Wait for a reply before retransmitting with the same Identifier. |
| `retransmit-attempts` | uint32, 1.. | 3 | Sends to this server, the first included, before the next server is tried. |
| `status-server` | boolean | false | Probe a dead server with Status-Server (rfc5997) when its dead time expires, and return it to rotation on a signed answer. FreeRADIUS answers only with `status_server` enabled. |

An Access-Challenge is treated as a reject. Every server dead refuses
the admission; it is never accepted.

## Accounting

A policy with an accounting group or endpoint sends Start when the
session is up, Interim-Update on the interval, and Stop when it ends.
Records are journaled: a Start or Stop that is not acknowledged is
retried, across a CP restart, until it is. The interval in force is
the service profile's `acct-interim-interval` when set, else the
Access-Accept's (or the HTTP reply's) `Acct-Interim-Interval`;
neither means no interims.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `service-profile/config/acct-interim-interval` | uint32, seconds, 60.. | - | Interim interval for sessions under this service profile, overriding the Accept (rfc2869 2.1). |

Each server group also receives an Accounting-On once per CP state
epoch (rfc2866 5.1).

A Start or Stop that can never be delivered (the server is gone for
good) can be given up with the action
`/subscriber-management/subscribers/subscriber[id=<id>]/state/accounting/clear`,
invoked through the management interface (see [gNMI](../manage/gnmi.md)).
A pending Start leaves the session up and unaccounted; a pending Stop
deletes the session's context. A session with nothing pending is
refused.

## RADIUS attributes

The vendor attributes are under the veesix ::networks private
enterprise number 66471. The FreeRADIUS dictionary:

```
VENDOR          Veesix                  66471
BEGIN-VENDOR    Veesix
ATTRIBUTE       Veesix-Service-Profile          1       string
ATTRIBUTE       Veesix-Upstream-Rate            2       integer
ATTRIBUTE       Veesix-Downstream-Rate          3       integer
ATTRIBUTE       Veesix-Nat-Pool                 4       string
ATTRIBUTE       Veesix-L2GW-Handoff-Group       5       string
ATTRIBUTE       Veesix-L2GW-SVLAN               6       integer
ATTRIBUTE       Veesix-L2GW-CVLAN               7       integer
ATTRIBUTE       Veesix-BFD                      8       integer
ATTRIBUTE       Veesix-Network-Instance         9       string
ATTRIBUTE       Veesix-Upstream-Policer         10      string
ATTRIBUTE       Veesix-Downstream-Policer       11      string
ATTRIBUTE       Veesix-Downstream-Scheduler     12      string
END-VENDOR      Veesix
```

### Access-Request

| Attribute | When |
| --- | --- |
| User-Name (1) | Always: the policy's username. |
| User-Password (2) | PAP: the peer's password. IPoE: the policy's `password` template. |
| CHAP-Password (3), CHAP-Challenge (60) | CHAP. The challenge always travels as CHAP-Challenge. |
| Service-Type (6) | Always Framed-User. |
| Framed-Protocol (7) | PPP for PAP and CHAP. |
| NAS-Identifier (32) | Always, the group's `nas-identifier`. |
| NAS-IP-Address (4) | Only when the server has `source-address`. |
| NAS-Port-Type (61) | Always, the policy's `nas-port-type`. |
| NAS-Port-Id (87) | Always, the policy's `nas-port-id-format`. No NAS-Port is ever sent. |
| Calling-Station-Id (31) | The client MAC, when the session has one (an LNS session has none). |
| Acct-Session-Id (44) | Always. |
| Vendor-Specific, DSL Forum (3561) | Agent-Circuit-Id (1) and Agent-Remote-Id (2) when the access node supplied them, each truncated to 63 octets. |
| Tunnel-Type, Tunnel-Medium-Type, Tunnel-Client-Endpoint, Tunnel-Server-Endpoint, Acct-Tunnel-Connection, Tunnel-Client-Auth-ID | On an LNS, the tunnel the session arrived through, untagged. |
| Message-Authenticator (80) | Always. |

### Access-Accept

Attributes are read by type. An unknown type is counted
(`unknown-attributes`) and skipped. An Accept that names a pool or
profile the configuration lacks is treated as a reject, by name.

| Attribute | Effect |
| --- | --- |
| Service-Type (6) | Anything but Framed-User is a reject. |
| Framed-Protocol (7) | Anything but PPP is a reject. |
| Framed-IP-Address (8) | A static address. 255.255.255.254 and 255.255.255.255 mean allocate from the pool. |
| Framed-IP-Netmask (9) | The static address's mask; ignored without an address. |
| Framed-Pool (88) | The IPv4 pool. |
| Framed-Route (22) | A route to the session (`prefix[/len] gateway [metrics]`, classful length when omitted). Among the metrics, `tag N` gives the route the tag N; other numbers are ignored, and a route with any other word is skipped and counted under `aaa/radius/drops` (`framed-route not parseable`). |
| Framed-IPv6-Route (99) | An IPv6 route to the session; the prefix length is required. Metrics as Framed-Route's. |
| MS-Primary-DNS-Server, MS-Secondary-DNS-Server (Microsoft 311, 28 and 29) | IPv4 DNS servers. |
| Framed-IPv6-Address (168) | A static IA_NA address. |
| Framed-IPv6-Prefix (97) | A /128 is a static IA_NA address; a shorter prefix is the session's SLAAC prefix, PPP or IPoE. |
| Framed-Interface-Id (96) | The interface identifier IPv6CP suggests. |
| Delegated-IPv6-Prefix (123) | A static delegated prefix. |
| Stateful-IPv6-Address-Pool (172) | The IPv6 pool. |
| Delegated-IPv6-Prefix-Pool (171) | The PD pool. |
| Framed-IPv6-Pool (100) | The SLAAC pool (a pd-pool of length 64). |
| DNS-Server-IPv6-Address (169) | IPv6 DNS servers, in order. |
| Veesix-Service-Profile (26/66471/1) | The service profile. Read ahead of Filter-Id. |
| Filter-Id (11) | The service profile, when Veesix-Service-Profile is absent. |
| Veesix-Upstream-Rate, Veesix-Downstream-Rate (2, 3) | kbit/s, overriding the rate of the service profile's policer in that direction (see [QoS](qos.md)). |
| Veesix-Nat-Pool (4) | The CGNAT pool, over the service profile's (see [CGNAT](cgnat.md)). |
| Veesix-L2GW-Handoff-Group, -SVLAN, -CVLAN (5, 6, 7) | Where a wholesale line leaves (see [L2GW](l2gw.md)). A VLAN outside 1 to 4094 is a reject. |
| Veesix-BFD (8) | 0 turns the session's BFD off, 1 on, over the service profile's `bfd` `enabled` (see [IPoE subscriber liveness](subscriber-bfd.md)). Any other value is counted and ignored. |
| Veesix-Network-Instance (9) | The network instance the session is routed in. A session's instance is its pool's, so this is a check, not a choice: every family the session has a pool for (the Accept's or the profile's) must draw from one in this instance, or the session is refused naming the pool and its instance. With no pool applying, a static address that carries its mask (Framed-IP-Address with Framed-IP-Netmask) is routed in this instance, so addresses managed in RADIUS need no pool in a VRF; advertise them with the group's `subscriber-routes` and `redistribute SUBSCRIBER` in the instance's BGP family ([Resilience groups](../resilience/groups.md)). A session with neither a pool nor such an address is refused. An IPoE circuit's unnumbered interface still needs an address in the pool's subnet, as for any pool. |
| Veesix-Upstream-Policer, Veesix-Downstream-Policer (10, 11) | A configured policer by name, over the service profile's in that direction. The downstream one replaces the profile's downstream policer or scheduler. Veesix-Upstream-Rate and -Downstream-Rate apply over it as over the profile's. |
| Veesix-Downstream-Scheduler (12) | A configured scheduler profile by name, replacing the profile's downstream policer or scheduler. It needs a rate: the profile's `downstream-rate` or Veesix-Downstream-Rate. Never beside Veesix-Downstream-Policer. |
| Session-Timeout (27) | The session's lifetime in seconds. |
| Idle-Timeout (28) | Seconds without traffic before the session ends. |
| Acct-Interim-Interval (85) | Interim interval; below 60 is raised to 60. |
| Class (25) | Echoed in every Accounting-Request. |
| User-Name (1) | The User-Name of the accounting records. |
| Tunnel attributes (rfc2868, 64 to 67, 69, 81 to 83, 90, 91) | Hand the session to an LNS (see [L2TP](l2tp.md)). With a usable tunnel set, the address attributes above are ignored. |

### Accounting-Request

Start, Interim-Update and Stop carry Acct-Status-Type, Acct-Session-Id,
User-Name (the Accept's when it sent one, else the policy's), the NAS
set as in the Access-Request, Service-Type, Framed-Protocol (PPPoE),
the bound Framed-IP-Address, Framed-IPv6-Address and the same address
as a /128 Framed-IPv6-Prefix, Delegated-IPv6-Prefix, the SLAAC prefix
as Framed-IPv6-Prefix, Calling-Station-Id, every Class, Acct-Authentic
(RADIUS, Local or Remote), Acct-Delay-Time, Event-Timestamp, the DSL
Forum pair, the tunnel attributes of a tunnelled session (with
Acct-Tunnel-Connection), and the Veesix L2GW attributes of a
wholesale line.

Interim-Update and Stop add Acct-Input-Octets, Acct-Output-Octets,
Acct-Input-Gigawords, Acct-Output-Gigawords, Acct-Input-Packets,
Acct-Output-Packets and Acct-Session-Time. Counters are cumulative
from the session's start, both address families summed. Stop adds
Acct-Terminate-Cause:

| Cause | Value | When |
| --- | --- | --- |
| User-Request | 1 | DHCP RELEASE, LCP Terminate-Request or PADT. |
| Lost-Carrier | 2 | Lease expiry, or keepalive timeout. |
| Lost-Service | 3 | A user plane fault or state loss. |
| Idle-Timeout | 4 | No traffic for the idle timeout. |
| Session-Timeout | 5 | The session lifetime passed. |
| Admin-Reset | 6 | `osvbng clear subscriber` or a Disconnect-Request. |
| NAS-Request | 10 | The CP ended the session for its own reasons. |
| User-Error | 17 | DHCP DECLINE or a failed negotiation. |

## CoA and Disconnect

The dynamic authorization server answers Disconnect-Request and
CoA-Request (rfc5176). Clients are configured by their exact source
address, each with its own secret and scoped to one server group: a
client sees only sessions whose policy names that group for
authentication or accounting, and its NAS-Identifier or
NAS-IP-Address, when sent, must be that group's.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `dynamic-authorization/config/enabled` | boolean | false | Listen for requests. Clients may be configured while this is false. |
| `listen-address` | IPv4 address | - | The address bound and replied from. Unset, every address, each reply from the address the request was sent to. |
| `bind-interface` | device name | - | Bind the listener to a CP-host device, the management VRF the clients arrive through. Without it, a request that arrives in a VRF does not reach the listener. A missing device is a bind failure retried every second. |
| `port` | uint16 | 3799 | UDP port. |
| `replay-window` | uint32, 1..3600 seconds | 300 | Both the duplicate cache lifetime and the Event-Timestamp tolerance (rfc5176 6.3). |
| `require-event-timestamp` | boolean | false | Discard a request without Event-Timestamp. One present is always checked. |
| `clients/client/config/address` | IPv4 address | - | The client's source address. |
| `secret-key` | string, sensitive | mandatory | The client's own secret. |
| `server-group` | server group | mandatory | The client's scope. |
| `require-message-authenticator` | boolean | false | Discard a request without Message-Authenticator. One present is always verified. |

A request identifies its session by any of User-Name, Acct-Session-Id,
NAS-Port-Id, Framed-IP-Address, Framed-IPv6-Address,
Framed-IPv6-Prefix, Calling-Station-Id, the DSL Forum
Agent-Circuit-Id and Agent-Remote-Id, or Veesix-Network-Instance,
which narrows an address to the instance it is routed in (an address
is unique within its instance only). An instance the configuration
lacks matches no session. A Disconnect-Request ends the session with
Admin-Reset; its Class goes into the Stop.

A CoA-Request may change:

- the service profile, by Veesix-Service-Profile, else Filter-Id;
- Veesix-Upstream-Rate and Veesix-Downstream-Rate, in kbit/s, 0
  lifting an earlier override;
- Veesix-Nat-Pool;
- Veesix-BFD, 0 turning the session's BFD off and 1 on; any other
  value refuses the request (407);
- Veesix-Upstream-Policer, Veesix-Downstream-Policer and
  Veesix-Downstream-Scheduler, by name; a downstream policer clears a
  scheduler an earlier change named and the other way round; a name
  the configuration lacks, both downstream at once, or a scheduler
  with no rate refuses the request (407);
- Session-Timeout, as seconds from the request's receipt, 0 lifting
  the limit;
- Idle-Timeout, 0 lifting the limit;
- Acct-Interim-Interval, floored at 60, and still overridden by the
  service profile's `acct-interim-interval`;
- Class, replacing every Class the session holds.

Anything else is refused. The NAK's Error-Cause:

| Error-Cause | When |
| --- | --- |
| 401 Unsupported-Attribute | An attribute outside the table for that request. |
| 402 Missing-Attribute | No identifying attribute, or a CoA that changes nothing. |
| 403 NAS-Identification-Mismatch | NAS-Identifier or NAS-IP-Address not the client's group's. |
| 404 Invalid-Request | An identifying attribute repeated or malformed. |
| 405 Unsupported-Service | A Service-Type in a CoA. |
| 407 Invalid-Attribute-Value | A change that cannot be applied, such as a pool the configuration lacks or a repeated value. |
| 503 Session-Context-Not-Found | No session matches in the client's scope. |
| 506 Resources-Unavailable | The change could not be made now. |

## Vendor attribute maps

A RADIUS server set up for another vendor's BNG answers in that
vendor's attributes: Cisco-AVPair strings such as `addr-pool=POOL`,
or Juniper's subscriber attributes under vendor 4874. Without a map
osvbng skips those in an Access-Accept and refuses them in a
CoA-Request. A server group's attribute map translates them instead,
and adds the vendor's attributes to what the group is sent.

Nothing is defined by default. The repository ships two files to
import, each holding only that vendor's definitions and a map named
for it:

| File | Map | What it does |
| --- | --- | --- |
| [`docs/config/radius/cisco.json`](https://github.com/veesix-networks/osvbng/blob/main/docs/config/radius/cisco.json) | `cisco` | Reads Cisco-AVPair `addr-pool=` and `ip:addr-pool=` (IPv4 pool), `primary-dns=` and `secondary-dns=`, `stateful-ipv6-address-pool=`, `delegated-ipv6-pool=`, `vrf-id=` (network instance), `sub-qos-policy-in=` and `sub-qos-policy-out=` (the upstream and downstream policer by name), each of those three also with the `ip:` prefix an IOS XE router sends; sends `circuit-id-tag=` and `remote-id-tag=` in every Access-Request and Accounting-Request, as an ASR9K BNG does. |
| [`docs/config/radius/juniper.json`](https://github.com/veesix-networks/osvbng/blob/main/docs/config/radius/juniper.json) | `juniper` | Reads ERX-Primary-Dns (26-4874-4), ERX-Secondary-Dns (26-4874-5), ERX-IPv6-Delegated-Pool-Name (26-4874-161), ERX-Virtual-Router-Name (26-4874-1, `logical-system:routing-instance`; `default:` is dropped, and a value with another logical system names no instance and is refused) as the network instance, and ERX-Ingress-Policy-Name and ERX-Egress-Policy-Name (26-4874-10, -11) as the upstream and downstream policer. Junos names an interface policy there, which may hold filters as well as policers; osvbng reads the name as a policer, so a server that names filters there needs those two rules removed. |

The names are FreeRADIUS's (`dictionary.cisco`, `dictionary.erx`), so
they match what the server already uses. Import one and select it on
the group:

```bash
osvbng configure
osvbng set /subscriber-management/aaa/radius "$(cat docs/config/radius/cisco.json)"
osvbng set '/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/config/attribute-map' cisco
osvbng commit -m "cisco attribute map"
```

The import merges: a dictionary entry or a rule of the same name or id
already in the configuration takes the file's values. Once imported,
the map is ordinary configuration to change, extend or copy. An
operator's own rule beside the shipped ones:

```bash
osvbng set '/subscriber-management/aaa/radius/attribute-maps/attribute-map[name=cisco]/rules/rule[id=300]' \
  '{"config": {"id": 300, "direction": "REPLY", "attribute": "Cisco-AVPair", "prefix": "subscriber:service-profile=", "target": "SERVICE_PROFILE"}}'
```

### Dictionary

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `dictionary/attribute/config/name` | name | - | The name rules refer to. |
| `vendor-id` | 1 to 16777215 | - | The vendor's private enterprise number. 66471, osvbng's own, is refused. |
| `vendor-type` | 1 to 255 | - | The vendor type of the sub-attribute. |
| `format` | `TEXT`, `INTEGER` | `TEXT` | `INTEGER` is four octets, most significant first. |

### Rules

A map's rules apply in id order.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `attribute-maps/attribute-map/rules/rule/config/id` | uint32 | - | The rule's order. |
| `direction` | `REPLY`, `REQUEST`, `ACCOUNTING` | - | `REPLY` reads an Access-Accept, CoA-Request or Disconnect-Request; `REQUEST` adds to every Access-Request; `ACCOUNTING` to every Accounting-Request of a session. |
| `attribute` | dictionary name | - | The vendor attribute. |
| `prefix` | string | - | `REPLY` on a `TEXT` attribute: match only a value starting with this text; the value is what follows. Unset, the whole value. |
| `target` | see below | - | `REPLY`: what the value sets. |
| `unit` | `KBPS`, `MBPS` | `KBPS` | A rate target's unit. |
| `value` | template | - | `REQUEST`, `ACCOUNTING`: the value sent, over `$circuit$`, `$mac-address$`, `$svlan$`, `$cvlan$`, `$circuit-id$`, `$remote-id$`, `$hostname$`, `$peer-id$`. |

A `REPLY` rule's value is rewritten into the attribute osvbng already
reads for its target, before the Accept or the CoA is read, so it is
checked and applied exactly as that attribute is: a mapped pool the
configuration lacks refuses the session by name, and a CoA through
the map is ACKed or NAKed as the native attribute would be. The CoA
uses the map of the group its client is scoped to.

| Target | Read as | Value |
| --- | --- | --- |
| `SERVICE_PROFILE` | Veesix-Service-Profile | a name |
| `IPV4_POOL` | Framed-Pool | a name |
| `IPV6_POOL` | Stateful-IPv6-Address-Pool | a name |
| `PD_POOL` | Delegated-IPv6-Prefix-Pool | a name |
| `NAT_POOL` | Veesix-Nat-Pool | a name |
| `UPSTREAM_RATE`, `DOWNSTREAM_RATE` | Veesix-Upstream-Rate, -Downstream-Rate | a number in `unit` |
| `BFD` | Veesix-BFD | 0 or 1 |
| `NETWORK_INSTANCE` | Veesix-Network-Instance | a name; in a CoA or a Disconnect it identifies the session |
| `UPSTREAM_POLICER`, `DOWNSTREAM_POLICER` | Veesix-Upstream-Policer, -Downstream-Policer | a policer's name |
| `DOWNSTREAM_SCHEDULER` | Veesix-Downstream-Scheduler | a scheduler profile's name |
| `SESSION_TIMEOUT`, `IDLE_TIMEOUT` | Session-Timeout, Idle-Timeout | seconds |
| `DNS_PRIMARY`, `DNS_SECONDARY` | MS-Primary-DNS-Server, MS-Secondary-DNS-Server | an IPv4 address |

A `TEXT` value for a number is decimal, for an address a dotted quad;
an `INTEGER` attribute carries four octets.

- **The native attribute wins.** A target the packet already carries
  in osvbng's own attribute is not overwritten; between two rules for
  one target, the lower id wins.
- **What a rule cannot read is skipped.** A value that is not a
  number, not an address, empty or too large for its target is
  counted `unusable` and the session goes on without it; in a CoA it
  is a NAK with 407.
- **An attribute no rule matches** is skipped in an Accept as before,
  and is a 401 in a CoA.
- **A request or accounting attribute is sent only when it has a
  value.** A rule whose template names a variable the session lacks is
  `omitted`, never sent with the variable blank, as is one past 253
  octets.

Each rule's `state/counters` shows `matched`, `shadowed`, `unusable`
and `omitted`. A dictionary entry with the wrong vendor or type never
fails on the wire; its rules simply never match, and the counters are
how to see it:

```bash
osvbng show '/subscriber-management/aaa/radius/attribute-maps/attribute-map[name=cisco]/rules'
```

## HTTP endpoints

An endpoint is a base URL. The CP POSTs the authenticate document to
`<url>/authenticate` and every accounting document to
`<url>/accounting`, over TLS 1.2 or later only.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name | - | The name a policy selects. |
| `url` | https URL | mandatory | Scheme, host, port and path. Plain http, a query, a fragment and a trailing slash are refused. |
| `nas-identifier` | string, 1..253 | mandatory | The `nas_identifier` of every document. |
| `timeout` | uint32, seconds, 1.. | 5 | The whole exchange, dial to last byte. The authenticate request is sent once and never retried. |
| `dead-time` | uint32, seconds | 30 | After a transport error, a timeout or a 5xx, admissions under policies naming the endpoint are refused at once for this long; the first one after is the probe. A 503's Retry-After extends it. |
| `source-address` | IPv4 address | - | Local address of the connections. |
| `bind-interface` | device name | - | CP-host device the connections bind to, as for a RADIUS server. |
| `authentication-method` | `NONE`, `BASIC`, `BEARER` | NONE | The Authorization header sent on every request. |
| `username`, `password` | string, sensitive password | - | The Basic credentials. No colon in the username. |
| `token` | string, sensitive | - | The Bearer token. |
| `ca-certificate` | PEM | - | Trust anchors for the server's chain. Unset, the image's roots. Verification cannot be turned off; a self-signed server puts its own certificate here. |
| `client-certificate`, `client-key` | PEM, sensitive key | - | Presented when the server asks. Both or neither. |

The client follows no redirect, uses no proxy, reads at most 64 KiB
of a reply and requires `application/json` on it.

### The authenticate document

```
{
  "version": 1,
  "nas_identifier": "bng-london-1",
  "policy": "wholesale-http",
  "username": "DEV-1",
  "access_protocol": "IPOE",
  "circuit": "ac-1",
  "client_mac": "02:00:00:00:07:01",
  "outer_vlan": 100,
  "inner_vlan": 7,
  "evidence": {
    "circuit_id": "eth 0/1/1:100.7",
    "remote_id": "DEV-1",
    "hostname": "cpe",
    "peer_id": "alice"
  },
  "credentials": {"protocol": "PAP", "password": "secret"},
  "acct_session_id": "sess-ac-1-0123456789abcdef"
}
```

`outer_vlan` and `inner_vlan` are 0 when absent. Absent `evidence`
members are omitted, and the object too when empty. `credentials` is
present for PPP only; CHAP sends
`{"protocol": "CHAP", "id": 1, "challenge": "<base64>", "response": "<base64>"}`.

The reply, with status 200:

```
{
  "version": 1,
  "accept": true,
  "reason": "text",
  "service_profile": "gold",
  "ipv4_address": "100.64.0.50",
  "ipv4_netmask": "255.255.252.0",
  "ipv4_pool": "homes",
  "dns_servers": ["9.9.9.9", "149.112.112.112"],
  "session_timeout": 86400,
  "idle_timeout": 300,
  "acct_interim_interval": 600,
  "class": ["<base64>"],
  "accounting_username": "alice@isp",
  "framed_routes": ["192.0.2.0/24"],
  "ipv6_address": "2001:db8:2::100",
  "ipv6_pool": "homes6",
  "delegated_prefix": "2001:db8:100:aa00::/56",
  "pd_pool": "pd",
  "ipv6_dns_servers": ["2001:db8::53"],
  "slaac_prefix": "2001:db8:3::/64",
  "slaac_pool": "slaac",
  "interface_id": "0011223344556677",
  "bfd": true
}
```

`version` and `accept` are required; everything else is optional and
means what the RADIUS attribute of the same name means; `bfd` is
Veesix-BFD as a boolean. `{"version":
1, "accept": true}` is a plain accept. An unknown field is counted in
`/subscriber-management/aaa/http/drops` and skipped. A field that
does not parse, or names a pool or profile the configuration lacks,
refuses the admission by name.

| Status | Result |
| --- | --- |
| 200 | The reply above. |
| 401, 403 | Refused, counted `unauthorized`, endpoint not marked dead. |
| Other 4xx, 3xx, other 2xx | Refused, counted `failures`, not marked dead. |
| 5xx, timeout, transport error | Refused, endpoint dead for `dead-time`. |

### The accounting document

```
{
  "version": 1,
  "event": "interim",
  "nas_identifier": "bng-london-1",
  "acct_session_id": "sess-ac-1-0123456789abcdef",
  "policy": "wholesale-http",
  "username": "DEV-1",
  "access_protocol": "IPOE",
  "circuit": "ac-1",
  "client_mac": "02:00:00:00:07:01",
  "outer_vlan": 100,
  "inner_vlan": 7,
  "evidence": {"remote_id": "DEV-1"},
  "class": ["<base64>"],
  "authentic": "remote",
  "ipv4_address": "100.64.0.50",
  "ipv6_address": "2001:db8:2::100",
  "delegated_prefix": "2001:db8:100:aa00::/56",
  "established_at": "2026-11-11T10:00:00Z",
  "event_at": "2026-11-11T10:10:00Z",
  "sent_at": "2026-11-11T10:10:03Z",
  "delay": 3,
  "input_octets": 123456,
  "output_octets": 654321,
  "input_packets": 1000,
  "output_packets": 2000,
  "session_time": 600
}
```

`event` is `start`, `interim` or `stop`. A stop adds
`terminate_cause` (`USER_REQUEST`, `LOST_CARRIER` and the rest of the
table above). Counters appear on interim and stop and are 64-bit.
`authentic` is `local`, `radius` or `remote`. Any 2xx acknowledges the
record. Anything else is retried on a backoff that doubles to 60
seconds, without limit. A retry carries the same `acct_session_id`,
`event` and `event_at` with a new `sent_at` and a larger `delay`, so
the server can tell it is the same record.

## Example

Three policies: IPoE subscribers authenticated by RADIUS with a
password template, PPPoE subscribers from the local store accounted
to RADIUS, and wholesale lines authenticated and accounted over HTTP.
The RADIUS group has two servers in failover order and one CoA
client.

```json
{
  "subscriber-management": {
    "service-profiles": {"service-profile": [
      {"config": {"name": "basic"}},
      {"config": {"name": "gold", "acct-interim-interval": 300}}
    ]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "homes", "prefix": "100.64.0.0/22", "range-start": "100.64.0.10", "range-end": "100.64.3.250", "dns-server": ["9.9.9.9", "149.112.112.112"]}}
    ]},
    "aaa": {
      "radius": {
        "server-groups": {"server-group": [
          {"config": {"name": "radius-main", "nas-identifier": "bng-london-1", "dead-time": 30},
           "servers": {"server": [
             {"config": {"address": "192.0.2.10", "secret-key": "a-long-shared-secret-1", "source-address": "192.0.2.1", "timeout": 3, "retransmit-attempts": 3}},
             {"config": {"address": "192.0.2.11", "secret-key": "a-long-shared-secret-2", "source-address": "192.0.2.1", "status-server": true}}
           ]}}
        ]},
        "dynamic-authorization": {
          "config": {"enabled": true, "listen-address": "192.0.2.1", "require-event-timestamp": true},
          "clients": {"client": [
            {"config": {"address": "192.0.2.10", "secret-key": "a-coa-secret", "server-group": "radius-main", "require-message-authenticator": true}}
          ]}
        }
      },
      "http": {
        "endpoints": {"endpoint": [
          {"config": {"name": "oss", "url": "https://oss.example.net:8443/aaa/v1", "nas-identifier": "bng-london-1",
                      "timeout": 5, "dead-time": 30, "authentication-method": "BEARER", "token": "an-api-token"}}
        ]}
      },
      "policies": {"policy": [
        {"config": {"name": "ipoe-radius", "authentication-provider": "RADIUS", "username-format": "$remote-id$"},
         "radius": {"config": {"authentication-group": "radius-main", "accounting-group": "radius-main", "password": "ipoe-$circuit$"}}},
        {"config": {"name": "pppoe-local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"},
         "radius": {"config": {"accounting-group": "radius-main"}}},
        {"config": {"name": "wholesale-http", "authentication-provider": "HTTP", "username-format": "$circuit-id$"},
         "http": {"config": {"authentication-endpoint": "oss", "accounting-endpoint": "oss"}}}
      ]},
      "users": {"user": [
        {"config": {"username": "alice", "password": "alice-secret", "service-profile": "gold"}},
        {"config": {"username": "bob", "password": "bob-secret", "ipv4-address": "100.64.3.251", "ipv4-pool": "homes"}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "ipoe-homes", "aaa-policy": "ipoe-radius", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "pppoe-homes", "aaa-policy": "pppoe-local", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "wholesale", "aaa-policy": "wholesale-http", "service-profile": "basic", "ipv4-pool": ["homes"]}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat aaa.json)"
osvbng commit -m "aaa policies"
```

## State

| Command | What it shows |
| --- | --- |
| `osvbng show radius` | Each server: dead-since, access and accounting requests, accepts, rejects, timeouts. |
| `osvbng show /subscriber-management/aaa/radius/server-groups` | Groups with `refused` (every server dead) and `queue-overflow`, and every server counter: retries, `invalid-authenticator`, `malformed`, `unknown-attributes`, `socket-errors`, `unmatched-replies`, `status-server-probes`. |
| `osvbng show /subscriber-management/aaa/radius/dynamic-authorization` | The server's discards with no client (`unknown-source`, `malformed`, `invalid-code`), and per client the Disconnect and CoA requests, ACKs and NAKs, `duplicates`, `invalid-authenticator`, `stale-timestamps`, and NAKs by Error-Cause. |
| `osvbng show /subscriber-management/aaa/policies` | Each policy's `radius/state/counters/refused` and `http/state/counters/refused`. |
| `osvbng show /subscriber-management/aaa/http/endpoints` | Each endpoint: `dead-since`, authenticate requests, accepts, rejects, `unauthorized`, `failures`, `timeouts`, `transport-errors`, accounting requests, acks and failures. |
| `osvbng show /subscriber-management/aaa/radius/drops` | Reply attributes ignored, by reason (a Filter-Id shadowed, an interim floored). The same under `aaa/http/drops`. |
| `osvbng show /subscriber-management/subscribers/subscriber[id=<id>]/state/accounting` | The session's Acct-Session-Id, accounting state (`NONE`, `START_PENDING`, `STARTED`, `STOP_PENDING`), username, interval in force and terminate cause. |

Sensitive leaves (secrets, passwords, tokens, keys) are never logged,
and are read back only by a principal allowed to write them.

## What is refused

At commit:

- A policy with provider `RADIUS` and no `radius/authentication-group`,
  or `authentication-group` set under another provider.
- A policy with provider `HTTP` and no `http/authentication-endpoint`,
  or `authentication-endpoint` set under another provider.
- An accounting group or accounting endpoint on an `ACCEPT_ALL`
  policy (rfc2866 5.6).
- Both `radius/accounting-group` and `http/accounting-endpoint` on one
  policy.
- An unknown variable in `username-format`, `radius/password`,
  `nas-port-id-format` or an attribute map rule's `value`.
- A dictionary entry under vendor 66471, on the DSL Forum
  Agent-Circuit-Id or Agent-Remote-Id (3561, types 1 and 2) or the
  Microsoft DNS pair (311, types 28 and 29), which osvbng sends or
  reads itself, or on a vendor and type another entry already has.
- An attribute map rule with the fields of another direction (a
  `REPLY` rule needs a `target` and takes no `value`; a `REQUEST` or
  `ACCOUNTING` rule needs a `value` and takes no `target`, `prefix` or
  `unit`), a `unit` on a target that is not a rate, a `prefix` on an
  `INTEGER` attribute, or a name target on an `INTEGER` attribute.
- An endpoint with `BASIC` and no username or password, `BEARER` and
  no token, or credentials that do not match its method.
- An endpoint `url` that is not https, or has a query, fragment or
  trailing slash.
- A `ca-certificate` that holds no certificate, or a
  `client-certificate` without its `client-key` (or a pair that does
  not match).

At admission, each counted on the policy or the server:

- A subscriber profile with no `aaa-policy`.
- A username that renders empty.
- An IPoE admission under a RADIUS policy with no `password`.
- A local user that is absent or disabled, a PAP password that does
  not match, or CHAP for a user with no password.
- An Accept or HTTP reply that names a pool, service profile or NAT
  pool the configuration lacks, or carries a Service-Type or
  Framed-Protocol osvbng does not serve.
- An Accept that names a network instance, policer or scheduler
  profile the configuration lacks, an instance the session's pools
  are not in, a downstream policer and scheduler together, or a
  scheduler with no rate (counted `network-instance-refused` and
  `aaa-qos-refused`).
- Every server of the group dead, or the HTTP endpoint dead.

## Limitations

- RADIUS servers and CoA clients are IPv4 only.
- Access-Challenge (EAP and the like) is not supported; it is a
  reject.
- A RADIUS server reachable only inside a user plane's network
  instance cannot be used: the CP's sockets live in the CP host's
  namespace, reached through a CP-host device with `bind-interface`.
- A CoA cannot change addresses, routes or tunnel attributes.

The lab suites that prove this: 06-pppoe-radius, 07-pppoe-local,
11-ipoe-radius, 18-radius-coa, 24-radius-vrf, 25-http-aaa,
30-radius-failover (see [Testing](../project/testing.md)).
