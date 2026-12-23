"""Votes, event answers, reply buttons, labels and chat state through the bridge."""

import sqlite3
from contextlib import closing
from typing import Any

import whatsapp
from rich_messages import _error, _get, _post, amount_to_cents

EVENT_ANSWERS = ("going", "not_going", "maybe")
CHAT_ACTIONS = ("archive", "unarchive", "pin", "unpin", "mute", "unmute")


def _origin(table: str, message_id: str, chat_jid: str) -> dict[str, Any] | None:
    """Chat and author of a poll or event the bridge has stored."""
    query = f"""SELECT t.chat_jid, t.creator, COALESCE(m.is_from_me, 0)
        FROM {table} t LEFT JOIN messages m ON m.id = t.message_id AND m.chat_jid = t.chat_jid
        WHERE t.message_id = ?"""
    try:
        with closing(sqlite3.connect(whatsapp.MESSAGES_DB_PATH)) as conn:
            row = conn.execute(query, (message_id,)).fetchone()
    except sqlite3.Error:
        return None
    if not row:
        return None
    return {
        "recipient": chat_jid or row[0],
        "message_id": message_id,
        "from_me": bool(row[2]),
        "sender_jid": row[1] or "",
    }


def _match_options(available: list[str], chosen: list[str]) -> list[str]:
    """Exact option names, forgiving case and surrounding spaces."""
    by_name = {name.strip().casefold(): name for name in available}
    out = []
    for name in chosen:
        match = name if name in available else by_name.get(str(name).strip().casefold())
        if match is None:
            raise ValueError(f"unknown option {name!r}. Options: {', '.join(available)}")
        out.append(match)
    return out


def vote_poll(message_id: str, options: list[str], chat_jid: str = "") -> dict[str, Any]:
    if not message_id:
        return _error("message_id is required")
    origin = _origin("polls", message_id, chat_jid)
    if not origin:
        return _error("Poll not found. The bridge must have been running when it arrived.")
    poll = _get("poll-results", {"message_id": message_id})
    if not poll.get("success"):
        return poll
    try:
        chosen = _match_options([o.get("name", "") for o in poll.get("options") or []], options or [])
    except ValueError as e:
        return _error(str(e))
    result = _post("vote-poll", {**origin, "options": chosen})
    if result.get("success"):
        result["voted"] = chosen
    return result


def respond_event(message_id: str, response: str, extra_guests: int = 0, chat_jid: str = "") -> dict[str, Any]:
    if response not in EVENT_ANSWERS:
        return _error(f"response must be one of: {', '.join(EVENT_ANSWERS)}")
    origin = _origin("wa_events", message_id, chat_jid)
    if not origin:
        return _error("Event not found. The bridge must have been running when it arrived.")
    return _post("respond-event", {**origin, "response": response, "extra_guests": extra_guests})


def _reply_buttons(labels: list[str], prefix: str = "") -> list[dict[str, str]]:
    return [
        {"id": f"{prefix}{label.strip()}", "text": label.strip()} for label in labels or [] if label and label.strip()
    ]


def send_buttons(
    recipient: str, text: str, buttons: list[str], footer: str = "", media_path: str = ""
) -> dict[str, Any]:
    replies = _reply_buttons(buttons)
    if not recipient or not (text or "").strip() or not replies:
        return _error("recipient, text and at least one button are required")
    payload: dict[str, Any] = {
        "recipient": recipient,
        "body": text.strip(),
        "footer": footer.strip(),
        "buttons": replies,
    }
    if media_path:
        payload["media_path"] = media_path
    return _post("send-buttons", payload)


def send_cards(recipient: str, text: str, cards: list[dict[str, Any]]) -> dict[str, Any]:
    if not recipient or not (text or "").strip() or len(cards or []) < 2:
        return _error("recipient, text and at least two cards are required")
    built = []
    for number, card in enumerate(cards, start=1):
        body = str(card.get("text") or "").strip()
        photo = str(card.get("media_path") or "").strip()
        replies = _reply_buttons(card.get("buttons") or [], f"{number}:")
        if not body or not photo or not replies:
            return _error(f"card {number} needs text, media_path and at least one button")
        built.append({"body": body, "media_path": photo, "buttons": replies})
    return _post("send-carousel", {"recipient": recipient, "body": text.strip(), "cards": built})


def send_catalog_link(
    recipient: str, phone: str, text: str = "", title: str = "", description: str = "", media_path: str = ""
) -> dict[str, Any]:
    digits = "".join(c for c in phone or "" if c.isdigit())
    if not recipient or not digits:
        return _error("recipient and the store phone are required")
    return _post(
        "send-catalog-link",
        {
            "recipient": recipient,
            "phone": digits,
            "text": text.strip(),
            "title": title.strip(),
            "description": description.strip(),
            "media_path": media_path,
        },
    )


def send_location(
    recipient: str, latitude: float, longitude: float, name: str = "", address: str = ""
) -> dict[str, Any]:
    return _post(
        "send-location",
        {"recipient": recipient, "latitude": latitude, "longitude": longitude, "name": name, "address": address},
    )


def send_order_pix(
    recipient: str,
    text: str,
    items: list[dict[str, Any]],
    key: str,
    key_type: str,
    merchant_name: str,
    city: str,
    reference: str,
) -> dict[str, Any]:
    lines, total = [], 0
    try:
        for item in items or []:
            quantity = int(item.get("quantity") or 1)
            cents = amount_to_cents(item.get("price"))
            lines.append({"name": str(item.get("name", "")).strip(), "quantity": quantity, "amount_cents": cents})
            total += quantity * cents
    except (AttributeError, TypeError, ValueError) as e:
        return _error(f"each item needs name, quantity and price in reais: {e}")
    if not lines or not city.strip():
        return _error("items and city are required")
    return _post(
        "send-order-pix",
        {
            "recipient": recipient,
            "reference_id": reference,
            "text": text,
            "key": key,
            "key_type": key_type,
            "merchant_name": merchant_name,
            "city": city,
            "total_cents": total,
            "items": lines,
        },
    )


def list_labels() -> dict[str, Any]:
    result = _get("labels", {})
    if result.get("success") and result.get("business") is False:
        result["message"] = "Labels exist only on WhatsApp Business accounts."
    return result


def set_chat_label(recipient: str, label: str = "", remove: list[str] | None = None) -> dict[str, Any]:
    if not recipient or not ((label or "").strip() or remove):
        return _error("recipient and a label to add or remove are required")
    return _post("chat-label", {"recipient": recipient, "name": (label or "").strip(), "remove": remove or []})


def set_chat_state(recipient: str, action: str, mute_hours: int = 0) -> dict[str, Any]:
    if action not in CHAT_ACTIONS:
        return _error(f"action must be one of: {', '.join(CHAT_ACTIONS)}")
    return _post("chat-state", {"recipient": recipient, "action": action, "mute_hours": mute_hours})
