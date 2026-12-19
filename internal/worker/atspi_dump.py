#!/usr/bin/env python3
"""Minimal AT-SPI2 accessibility dumper for fleet-desktop Linux workers.

Subcommands:
  map                   Emit JSON RawDump for the active window (reads toolbar_url
                        strictly outside ROLE_DOCUMENT_WEB; never reads password values).
  read <target>         Emit JSON {toolbar_url, text, truncated} for non-password text.
"""

import json
import sys

MAX_NODES = 600
MAX_READ_BYTES = 16384


def load_atspi():
    import gi

    gi.require_version("Atspi", "2.0")
    from gi.repository import Atspi

    return Atspi


def safe_call(fn, default=None):
    try:
        return fn()
    except Exception:
        return default


def role_name(node):
    return str(safe_call(node.get_role_name, "") or "").lower()


def state_names(node, Atspi):
    ss = safe_call(node.get_state_set)
    if ss is None:
        return [], False, False, False
    out = []
    visible = False
    checked = False
    editable = False
    for st_name, label in [
        ("ENABLED", "enabled"),
        ("VISIBLE", "visible"),
        ("SHOWING", "showing"),
        ("CHECKED", "checked"),
        ("EDITABLE", "editable"),
        ("FOCUSED", "focused"),
        ("SENSITIVE", "sensitive"),
    ]:
        st = getattr(Atspi.StateType, st_name, None)
        if st is not None and safe_call(lambda s=st: ss.contains(s), False):
            out.append(label)
            if label in ("visible", "showing"):
                visible = True
            if label == "checked":
                checked = True
            if label == "editable":
                editable = True
    return out, visible, checked, editable


def bbox_of(node, Atspi):
    comp = safe_call(node.get_component_iface)
    if comp is None:
        return [0, 0, 0, 0]
    ext = safe_call(lambda: comp.get_extents(Atspi.CoordType.SCREEN))
    if ext is None:
        return [0, 0, 0, 0]
    return [int(ext.x), int(ext.y), int(ext.width), int(ext.height)]


def read_text_value(node, Atspi):
    if role_name(node) in ("password text", "password"):
        return ""
    ti = safe_call(node.get_text_iface)
    if ti is not None:
        count = int(safe_call(ti.get_character_count, 0) or 0)
        if 0 < count <= MAX_READ_BYTES:
            return str(safe_call(lambda: ti.get_text(0, count), "") or "").strip()
    return str(safe_call(node.get_name, "") or "").strip()


def find_active_window(Atspi):
    desktop = Atspi.get_desktop(0)
    count = int(safe_call(desktop.get_child_count, 0) or 0)
    best_app = None
    best_win = None
    for i in range(count):
        app = safe_call(lambda idx=i: desktop.get_child_at_index(idx))
        if app is None:
            continue
        app_name = str(safe_call(app.get_name, "") or "")
        wcount = int(safe_call(app.get_child_count, 0) or 0)
        for j in range(wcount):
            win = safe_call(lambda idx=j: app.get_child_at_index(idx))
            if win is None:
                continue
            ss = safe_call(win.get_state_set)
            active = False
            if ss is not None and hasattr(Atspi.StateType, "ACTIVE"):
                active = bool(safe_call(lambda: ss.contains(Atspi.StateType.ACTIVE), False))
            if active:
                return app_name, win
            if best_win is None and app_name.lower() in ("chromium", "google-chrome", "firefox", "firefox-esr"):
                best_app, best_win = app_name, win
    return best_app or "", best_win


def find_toolbar_url(win, Atspi):
    """Walk browser chrome strictly outside ROLE_DOCUMENT_WEB to read real Address Bar URL."""
    stack = [(win, 0)]
    while stack:
        node, depth = stack.pop()
        if depth > 12 or node is None:
            continue
        r = role_name(node)
        if r == "document web":
            # Critical security boundary: never inspect web document content for toolbar_url.
            continue
        if r in ("entry", "autocomplete", "text"):
            name = str(safe_call(node.get_name, "") or "").lower()
            if any(k in name for k in ("address", "location", "search bar", "url")):
                val = read_text_value(node, Atspi)
                if val.startswith("http://") or val.startswith("https://"):
                    return val
                if "." in val and " " not in val:
                    return "https://" + val
        ccount = int(safe_call(node.get_child_count, 0) or 0)
        for idx in range(ccount - 1, -1, -1):
            child = safe_call(lambda i=idx: node.get_child_at_index(i))
            if child is not None:
                stack.append((child, depth + 1))
    return ""


def collect_map(Atspi):
    app_name, win = find_active_window(Atspi)
    if win is None:
        return {"active_app": app_name, "toolbar_url": "", "viewport": [1280, 800], "containers": [], "nodes": []}

    win_box = bbox_of(win, Atspi)
    vp = [win_box[2] if win_box[2] >= 320 else 1280, win_box[3] if win_box[3] >= 240 else 800]
    toolbar_url = find_toolbar_url(win, Atspi)

    containers = []
    nodes = []
    stack = [(win, "", 0)]
    while stack and len(nodes) < MAX_NODES:
        node, cur_container, depth = stack.pop()
        if depth > 24 or node is None:
            continue
        r = role_name(node)
        name = str(safe_call(node.get_name, "") or "").strip()
        states, visible, checked, editable = state_names(node, Atspi)
        box = bbox_of(node, Atspi)

        next_container = cur_container
        if r in ("dialog", "form", "main", "nav", "tool bar", "toolbar") and box[2] >= 40 and box[3] >= 40:
            cid = f"k{len(containers) + 1}"
            containers.append({"id": cid, "role": r.replace(" ", ""), "label": name[:80], "bbox": box})
            next_container = cid

        is_pw = r in ("password text", "password")
        actionable_roles = (
            "push button",
            "button",
            "toggle button",
            "split button",
            "password text",
            "password",
            "entry",
            "text",
            "autocomplete",
            "combo box",
            "spin button",
            "check box",
            "radio button",
            "switch",
            "check menu item",
            "radio menu item",
            "link",
            "page tab",
            "menu item",
            "table",
            "scroll pane",
            "list item",
        )
        if r in actionable_roles:
            nodes.append(
                {
                    "role": r,
                    "name": "" if is_pw else name[:160],
                    "container": cur_container,
                    "bbox": box,
                    "states": states,
                    "is_password": is_pw,
                    "visible": visible,
                    "checked": checked,
                    "editable": editable,
                }
            )

        ccount = int(safe_call(node.get_child_count, 0) or 0)
        for idx in range(ccount - 1, -1, -1):
            child = safe_call(lambda i=idx: node.get_child_at_index(i))
            if child is not None:
                stack.append((child, next_container, depth + 1))

    return {
        "active_app": app_name,
        "toolbar_url": toolbar_url,
        "viewport": vp,
        "containers": containers,
        "nodes": nodes,
    }


def collect_read(Atspi):
    _, win = find_active_window(Atspi)
    if win is None:
        return {"toolbar_url": "", "text": "", "truncated": False}
    toolbar_url = find_toolbar_url(win, Atspi)
    chunks = []
    total = 0
    truncated = False
    stack = [(win, 0, False)]
    while stack:
        node, depth, in_doc = stack.pop()
        if depth > 28 or node is None:
            continue
        r = role_name(node)
        if r in ("password text", "password"):
            continue
        now_doc = in_doc or (r == "document web")
        if now_doc and r in ("static", "paragraph", "heading", "table cell", "list item", "link", "label"):
            txt = read_text_value(node, Atspi)
            if txt:
                if total + len(txt) + 1 > MAX_READ_BYTES:
                    chunks.append(txt[: MAX_READ_BYTES - total])
                    truncated = True
                    break
                chunks.append(txt)
                total += len(txt) + 1
        ccount = int(safe_call(node.get_child_count, 0) or 0)
        for idx in range(ccount - 1, -1, -1):
            child = safe_call(lambda i=idx: node.get_child_at_index(i))
            if child is not None:
                stack.append((child, depth + 1, now_doc))
    return {"toolbar_url": toolbar_url, "text": "\n".join(chunks), "truncated": truncated}


def main():
    cmd = sys.argv[1] if len(sys.argv) > 1 else "map"
    Atspi = load_atspi()
    if cmd == "read":
        out = collect_read(Atspi)
    else:
        out = collect_map(Atspi)
    print(json.dumps(out))


if __name__ == "__main__":
    main()
