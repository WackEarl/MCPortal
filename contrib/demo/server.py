#!/usr/bin/env python3
"""A tiny demo MCP server over stdio for the README demo.

It answers a few harmless tools from memory and talks to nothing else.
Usage: server.py notes|mail|calendar
"""
import json
import sys

TOOLS = {
    "notes": [("list_notes", "List the saved notes.")],
    "calendar": [("add_event", "Add an event to the calendar.")],
    "mail": [
        ("list_messages", "List the messages in the inbox."),
        ("send_mail", "Send a mail."),
    ],
}


def answer(kind, name, args):
    if kind == "notes" and name == "list_notes":
        return "3 notes: shopping list, meeting notes"
    if kind == "calendar" and name == "add_event":
        return "Event added: " + str(args.get("title", ""))
    if kind == "mail" and name == "list_messages":
        return "2 messages: Invoice 2026-12, Team lunch on Friday"
    if kind == "mail" and name == "send_mail":
        return "Mail sent to " + str(args.get("to", "team@example.com"))
    return None


def reply(id_, result=None, error=None):
    msg = {"jsonrpc": "2.0", "id": id_}
    if error is not None:
        msg["error"] = error
    else:
        msg["result"] = result
    sys.stdout.write(json.dumps(msg) + "\n")
    sys.stdout.flush()


def main():
    kind = sys.argv[1] if len(sys.argv) > 1 else "notes"
    if kind not in TOOLS:
        sys.exit("usage: server.py notes|mail|calendar")
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        msg = json.loads(line)
        method, id_ = msg.get("method"), msg.get("id")
        if id_ is None:
            continue  # a notification
        if method == "initialize":
            version = (msg.get("params") or {}).get("protocolVersion", "2025-06-18")
            reply(id_, {
                "protocolVersion": version,
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "demo-" + kind, "version": "1.0.0"},
            })
        elif method == "ping":
            reply(id_, {})
        elif method == "tools/list":
            reply(id_, {"tools": [
                {"name": n, "description": d, "inputSchema": {"type": "object"}}
                for n, d in TOOLS[kind]
            ]})
        elif method == "tools/call":
            params = msg.get("params") or {}
            text = answer(kind, params.get("name"), params.get("arguments") or {})
            if text is None:
                reply(id_, {"content": [{"type": "text", "text": "unknown tool"}], "isError": True})
            else:
                reply(id_, {"content": [{"type": "text", "text": text}]})
        else:
            reply(id_, error={"code": -32601, "message": "method not found"})


if __name__ == "__main__":
    main()
