# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The lab's NETCONF client (ADR 0061 point 14; design/
# cp-config-and-reconcile.md "The lab"): ncclient, the library under
# Ansible's netconf modules, as a Robot keyword library. Every keyword
# takes a session alias so a suite drives several sessions at once (the
# lock holder and the one refused, the confirmed commit's issuer and
# the one that confirms). A refused operation never raises: it returns
# the rpc-error's fields so a case asserts the error-tag the server
# chose, which is what the suite proves. The host key is trusted by
# its value, never skipped (hostkey_b64).
#
#   Library    ${CURDIR}/lib/netconf.py

import re
import xml.etree.ElementTree as ET

from lxml import etree
from ncclient import manager
from ncclient.operations import RPCError
from ncclient.operations.rpc import GenericRPC
from ncclient.transport.errors import AuthenticationError, SSHError

BASE_NS = "urn:ietf:params:xml:ns:netconf:base:1.0"
YANG_NS = "urn:ietf:params:xml:ns:yang:1"
OSVBNG_NS = "urn:v6n:osvbng:netconf"

_sessions = {}


def _rpc_reply(reply):
    return {"ok": True, "xml": reply.xml}


def _rpc_error(err):
    info = ""
    if err.info is not None:
        info = err.info if isinstance(err.info, str) else etree.tostring(err.info).decode()
    return {
        "ok": False,
        "type": err.type,
        "tag": err.tag,
        "app_tag": err.app_tag or "",
        "path": err.path or "",
        "message": err.message or "",
        "info": info,
    }


def _run(alias, fn):
    try:
        return _rpc_reply(fn(_sessions[alias]))
    except RPCError as err:
        return _rpc_error(err)


def netconf_connect(alias, host, port, username, password=None, key_filename=None, hostkey_b64=None):
    """Opens a session and returns its session-id from the server's hello."""
    m = manager.connect(
        host=host,
        port=int(port),
        username=username,
        password=password,
        key_filename=key_filename,
        hostkey_b64=hostkey_b64,
        hostkey_verify=True,
        allow_agent=False,
        look_for_keys=False,
        timeout=30,
        device_params={"name": "default"},
    )
    _sessions[alias] = m
    _pending.pop(alias, None)
    return str(m.session_id)


def netconf_connect_should_fail(host, port, username, password=None, key_filename=None, hostkey_b64=None):
    """The server refuses the credentials; the failure is the result."""
    try:
        m = manager.connect(
            host=host, port=int(port), username=username, password=password, key_filename=key_filename,
            hostkey_b64=hostkey_b64, hostkey_verify=True, allow_agent=False, look_for_keys=False, timeout=30,
        )
    except (AuthenticationError, SSHError) as err:
        return str(err)
    m.close_session()
    raise AssertionError("the server accepted %s" % username)


def netconf_capabilities(alias):
    return [c for c in _sessions[alias].server_capabilities]


def netconf_close(alias):
    try:
        _sessions[alias].close_session()
    finally:
        _sessions.pop(alias, None)
        _pending.pop(alias, None)


def netconf_drop(alias):
    """Ends the transport without a close-session, the connection's loss."""
    m = _sessions.pop(alias)
    _pending.pop(alias, None)
    m._session.close()


def netconf_kill(alias, session_id):
    return _run(alias, lambda m: m.kill_session(str(session_id)))


def _filter(filter_xml):
    return ("subtree", filter_xml) if filter_xml else None


def netconf_get_config(alias, source="running", filter_xml=None, with_defaults=None):
    return _run(alias, lambda m: m.get_config(source=source, filter=_filter(filter_xml), with_defaults=with_defaults))


def netconf_get(alias, filter_xml=None):
    return _run(alias, lambda m: m.get(filter=_filter(filter_xml)))


def _config_element(config_xml):
    """The data wrapped in the config element edit-config takes."""
    cfg = etree.Element("{%s}config" % BASE_NS, nsmap={"nc": BASE_NS})
    cfg.append(etree.fromstring(config_xml))
    return cfg


def netconf_edit_config(alias, target, config_xml, default_operation=None, test_option=None, error_option=None,
                        acknowledge=None, message=None):
    """edit-config of a data document (the content, without the config
    element); the osvbng commit-options augment goes on a running target
    when acknowledge or message is given."""
    def run(m):
        if acknowledge is None and message is None:
            return m.edit_config(target=target, config=_config_element(config_xml), default_operation=default_operation,
                                 test_option=test_option, error_option=error_option)
        rpc = etree.Element("{%s}edit-config" % BASE_NS)
        t = etree.SubElement(rpc, "{%s}target" % BASE_NS)
        etree.SubElement(t, "{%s}%s" % (BASE_NS, target))
        if default_operation:
            etree.SubElement(rpc, "{%s}default-operation" % BASE_NS).text = default_operation
        rpc.append(_config_element(config_xml))
        _options(rpc, acknowledge, message)
        return m.dispatch(rpc)
    return _run(alias, run)


def netconf_close_all():
    """Ends every session a case left open, so one failure does not
    hold a lock into the next case."""
    for alias in list(_sessions):
        try:
            netconf_close(alias)
        except Exception:  # noqa: BLE001 - a session already gone is the point
            _sessions.pop(alias, None)


def _options(rpc, acknowledge, message):
    if acknowledge:
        for cls in acknowledge.split(","):
            etree.SubElement(rpc, "{%s}acknowledge-impact" % OSVBNG_NS).text = cls.strip()
    if message:
        etree.SubElement(rpc, "{%s}message" % OSVBNG_NS).text = message


def netconf_lock(alias, target="running"):
    return _run(alias, lambda m: m.lock(target=target))


def netconf_unlock(alias, target="running"):
    return _run(alias, lambda m: m.unlock(target=target))


def netconf_commit(alias, confirmed=False, timeout=None, persist=None, persist_id=None, acknowledge=None, message=None):
    def run(m):
        rpc = etree.Element("{%s}commit" % BASE_NS)
        if confirmed:
            etree.SubElement(rpc, "{%s}confirmed" % BASE_NS)
        if timeout is not None:
            etree.SubElement(rpc, "{%s}confirm-timeout" % BASE_NS).text = str(timeout)
        if persist is not None:
            etree.SubElement(rpc, "{%s}persist" % BASE_NS).text = persist
        if persist_id is not None:
            etree.SubElement(rpc, "{%s}persist-id" % BASE_NS).text = persist_id
        _options(rpc, acknowledge, message)
        return m.dispatch(rpc)
    return _run(alias, run)


def netconf_cancel_commit(alias, persist_id=None):
    return _run(alias, lambda m: m.cancel_commit(persist_id=persist_id))


def netconf_discard(alias):
    return _run(alias, lambda m: m.discard_changes())


def netconf_validate(alias, source="candidate"):
    return _run(alias, lambda m: m.validate(source=source))


def netconf_copy_config(alias, target, source):
    return _run(alias, lambda m: m.copy_config(target=target, source=source))


def netconf_get_schema(alias, identifier):
    """The module text, or the error."""
    result = _run(alias, lambda m: m.get_schema(identifier))
    if result["ok"]:
        root = ET.fromstring(result["xml"])
        data = root.find("{urn:ietf:params:xml:ns:yang:ietf-netconf-monitoring}data")
        result["text"] = data.text if data is not None else ""
    return result


def netconf_rpc(alias, rpc_xml):
    """A raw rpc body (an <action>, a get-schema with a version), as the
    client would send it."""
    return _run(alias, lambda m: m.dispatch(etree.fromstring(rpc_xml)))


def xml_count(xml_text, local_name):
    """The number of elements with the local name in a reply."""
    root = ET.fromstring(xml_text)
    return sum(1 for e in root.iter() if e.tag.split("}")[-1] == local_name)


def xml_text(xml_text, local_name):
    """The text of the first element with the local name, or an empty string."""
    root = ET.fromstring(xml_text)
    for e in root.iter():
        if e.tag.split("}")[-1] == local_name:
            return e.text or ""
    return ""


def xml_texts(xml_text, local_name):
    """Every text of the elements with the local name."""
    root = ET.fromstring(xml_text)
    return [e.text or "" for e in root.iter() if e.tag.split("}")[-1] == local_name]


def xml_leaves(xml_text, top):
    """Every leaf of the subtree rooted at the top-level element named
    top, as "name=value" strings, the shape gNMI's JSON_IETF is reduced
    to by json_leaves, so a get-config and a gNMI Get of one generation
    are compared through what both carry."""
    root = ET.fromstring(xml_text)
    out = []
    for e in root.iter():
        if e.tag.split("}")[-1] == top:
            _xml_leaves(e, out)
    return sorted(out)


_IDENTITY = re.compile(r"^[a-z][a-z0-9-]*:[A-Z][A-Z0-9_.]*$")


def _plain(value):
    """An identityref without its qualifier: JSON_IETF qualifies every
    identity by module (rfc7951 6.8) and XML leaves one in its own
    module's namespace bare (rfc7950 9.10.3); identities are UPPER_CASE
    by the modeling conventions (YM-13), so the shape is recognisable."""
    if _IDENTITY.match(value):
        return value.split(":", 1)[1]
    return value


def _xml_leaves(e, out):
    kids = list(e)
    if not kids:
        out.append("%s=%s" % (e.tag.split("}")[-1], _plain((e.text or "").strip())))
        return
    for k in kids:
        _xml_leaves(k, out)


def json_leaves(obj):
    """json_leaves of a decoded JSON_IETF object: every scalar as
    "name=value" with the module prefix dropped, numbers and booleans
    as YANG lexicals."""
    out = []
    _json_leaves(None, obj, out)
    return sorted(out)


def _json_leaves(name, v, out):
    if isinstance(v, dict):
        for k, x in v.items():
            _json_leaves(k.split(":")[-1], x, out)
    elif isinstance(v, list):
        for x in v:
            _json_leaves(name, x, out)
    elif isinstance(v, bool):
        out.append("%s=%s" % (name, "true" if v else "false"))
    elif v is None:
        out.append("%s=" % name)
    elif isinstance(v, str):
        out.append("%s=%s" % (name, _plain(v)))
    else:
        out.append("%s=%s" % (name, v))


def hostkey_b64(pub_file):
    """The base64 field of an OpenSSH public key file."""
    with open(pub_file) as f:
        return f.read().split()[1]


def strip_rpc_reply(xml_text):
    """The reply without its envelope, for a log."""
    return re.sub(r"<\?xml[^>]*>", "", xml_text).strip()


# Publication (vbng #448; design/cp-config-and-reconcile.md
# "Publication"): rfc5277's create-subscription through ncclient's own
# operation, the rfc8639 and rfc8641 RPCs through dispatch (ncclient has
# no helper for them), and the notifications the session receives,
# whichever RPC created the subscription, off ncclient's queue.

SN_NS = "urn:ietf:params:xml:ns:yang:ietf-subscribed-notifications"
YP_NS = "urn:ietf:params:xml:ns:yang:ietf-yang-push"
DS_NS = "urn:ietf:params:xml:ns:yang:ietf-datastores"
NOTIF_NS = "urn:ietf:params:xml:ns:netconf:notification:1.0"


def netconf_create_subscription(alias, filter_xml=None, stream=None, start_time=None, stop_time=None):
    """rfc5277 2.1.1 through ncclient's create_subscription."""
    return _run(alias, lambda m: m.create_subscription(filter=_filter(filter_xml), stream_name=stream,
                                                       start_time=start_time, stop_time=stop_time))


# _pending holds, per alias, the notifications a take_event looked past
# (the records of two bus topics reach a session in no fixed order), so
# a later take still finds them.
_pending = {}


def _next_notification(alias, timeout):
    pending = _pending.setdefault(alias, [])
    if pending:
        return pending.pop(0)
    n = _sessions[alias].take_notification(block=timeout > 0, timeout=timeout if timeout > 0 else None)
    return n.notification_xml if n is not None else None


def netconf_take_notification(alias, timeout=10):
    """The next notification the session received, as its XML, or an
    empty string when none arrives within the timeout (seconds)."""
    n = _next_notification(alias, float(timeout))
    return n or ""


def netconf_drain_notifications(alias):
    """Every notification already queued, as a list of XML strings."""
    out = []
    while True:
        n = _next_notification(alias, 0)
        if n is None:
            return out
        out.append(n)


def _sn_rpc(alias, name, inner_xml, ns=SN_NS):
    rpc = '<%s xmlns="%s" xmlns:yp="%s" xmlns:ds="%s">%s</%s>' % (name, ns, YP_NS, DS_NS, inner_xml, name)
    return _run(alias, lambda m: m.dispatch(etree.fromstring(rpc)))


def netconf_establish(alias, inner_xml):
    """rfc8639 establish-subscription; the result carries the id on ok."""
    r = _sn_rpc(alias, "establish-subscription", inner_xml)
    if r["ok"]:
        r["id"] = xml_text(r["xml"], "id")
    return r


def netconf_modify_subscription(alias, inner_xml):
    return _sn_rpc(alias, "modify-subscription", inner_xml)


def netconf_delete_subscription(alias, sub_id):
    return _sn_rpc(alias, "delete-subscription", "<id>%s</id>" % sub_id)


def netconf_kill_subscription(alias, sub_id):
    return _sn_rpc(alias, "kill-subscription", "<id>%s</id>" % sub_id)


def netconf_resync_subscription(alias, sub_id):
    return _sn_rpc(alias, "resync-subscription", "<id>%s</id>" % sub_id, ns=YP_NS)


def notification_event(xml_text_):
    """The local name of the notification's event element (the child
    after eventTime), empty when the text is not a notification."""
    try:
        root = etree.fromstring(xml_text_.encode())
    except etree.XMLSyntaxError:
        return ""
    for child in root:
        if etree.QName(child).localname != "eventTime":
            return etree.QName(child).localname
    return ""


def notification_event_time(xml_text_):
    return xml_text(xml_text_, "eventTime")


def yang_patch_edits(xml_text_):
    """The edits of a push-change-update as a list of dicts with
    operation and target (and the value's XML when present)."""
    root = etree.fromstring(xml_text_.encode())
    out = []
    for edit in root.iter("{%s}edit" % YP_NS):
        op = edit.find("{%s}operation" % YP_NS)
        target = edit.find("{%s}target" % YP_NS)
        value = edit.find("{%s}value" % YP_NS)
        out.append({
            "operation": op.text.strip() if op is not None and op.text else "",
            "target": target.text.strip() if target is not None and target.text else "",
            "value": "".join(etree.tostring(c).decode() for c in value) if value is not None else "",
        })
    return out


def netconf_take_event(alias, event, timeout=15, must_contain=None):
    """The first notification within the timeout (seconds) whose event
    element is named event and whose XML holds must_contain (when
    given); the others arriving before it are kept for later takes.
    Empty when none comes."""
    import time
    deadline = time.monotonic() + float(timeout)
    skipped = []
    try:
        while True:
            left = deadline - time.monotonic()
            if left <= 0:
                return ""
            n = _next_notification(alias, left)
            if n is None:
                return ""
            if notification_event(n) == event and (not must_contain or must_contain in n):
                return n
            skipped.append(n)
    finally:
        _pending.setdefault(alias, [])[0:0] = skipped


def seconds_between(earlier, later):
    """The seconds from one RFC 3339 timestamp to another."""
    from datetime import datetime
    def parse(s):
        s = s.strip()
        if s.endswith("Z"):
            s = s[:-1] + "+00:00"
        return datetime.fromisoformat(s)
    return (parse(later) - parse(earlier)).total_seconds()
