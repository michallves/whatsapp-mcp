"""Polls, events, contact cards, stickers and Pix messages through the bridge."""

import base64
import binascii
import os
import shutil
import uuid
from datetime import datetime
from decimal import ROUND_HALF_UP, Decimal, InvalidOperation
from typing import Any

import requests

import whatsapp

_MAX_STICKER_SOURCE_BYTES = 15 * 1024 * 1024
_STICKER_EXTENSIONS = {".png", ".jpg", ".jpeg", ".webp", ".gif", ".mp4", ".webm", ".mov"}


def _error(message: str) -> dict[str, Any]:
    return {"success": False, "message": message}


def _post(endpoint: str, payload: dict[str, Any], timeout: int = 90) -> dict[str, Any]:
    try:
        status, body = whatsapp._bridge_post_json(endpoint, payload, timeout=timeout)
    except requests.RequestException as e:
        return _error(f"Request error: {e}")
    if not body:
        return _error(f"Bridge answered HTTP {status} with no usable body")
    body.setdefault("success", status == 200)
    body.setdefault("message", f"Bridge answered HTTP {status}")
    return body


def _get(endpoint: str, params: dict[str, str]) -> dict[str, Any]:
    try:
        response = requests.get(
            f"{whatsapp.WHATSAPP_API_BASE_URL}/{endpoint}",
            params=params,
            headers=whatsapp._bridge_headers(),
            timeout=30,
        )
    except requests.RequestException as e:
        return _error(f"Request error: {e}")
    try:
        body = response.json()
    except ValueError:
        body = {"error": response.text.strip()}
    if response.status_code != 200:
        return _error(body.get("error") or f"Bridge answered HTTP {response.status_code}")
    body["success"] = True
    return body


def send_poll(
    recipient: str,
    question: str,
    options: list[str],
    allow_multiple: bool = False,
    hide_voter_names: bool = False,
    end_time: str = "",
    allow_add_option: bool = False,
) -> dict[str, Any]:
    if not recipient or not question.strip():
        return _error("recipient and question are required")
    try:
        end = parse_time(end_time, "end_time") if end_time else 0
    except ValueError as e:
        return _error(str(e))
    payload = {
        "recipient": recipient,
        "name": question.strip(),
        "options": [o.strip() for o in options or [] if o and o.strip()],
        "selectable_count": 0 if allow_multiple else 1,
        "hide_voter_names": hide_voter_names,
        "end_time": end,
        "allow_add_option": allow_add_option,
    }
    return _post("send-poll", payload)


def poll_results(message_id: str) -> dict[str, Any]:
    if not message_id:
        return _error("message_id is required")
    result = _get("poll-results", {"message_id": message_id})
    for option in result.get("options", []) or []:
        option["voters"] = [_voter_label(v) for v in option.get("voters") or []]
    return result


def _voter_label(user: str) -> dict[str, str]:
    jid = user if "@" in user else f"{user}@s.whatsapp.net"
    return {"jid": jid, "name": whatsapp.get_sender_name(jid)}


def send_contacts(recipient: str, contacts: list[dict[str, str]]) -> dict[str, Any]:
    if not recipient or not contacts:
        return _error("recipient and at least one contact are required")
    cards = []
    for c in contacts:
        if not isinstance(c, dict):
            return _error("each contact must be an object with name and phone")
        cards.append(
            {
                "name": str(c.get("name", "")).strip(),
                "phone": str(c.get("phone", "")).strip(),
                "organization": str(c.get("organization", "") or "").strip(),
                "email": str(c.get("email", "") or "").strip(),
            }
        )
    return _post("send-contact", {"recipient": recipient, "contacts": cards})


def _sniff_extension(data: bytes) -> str | None:
    if data.startswith(b"GIF8"):
        return ".gif"
    kind = whatsapp.image_kind(data)
    if kind == "jpeg":
        return ".jpg"
    return f".{kind}" if kind else None


def _write_staged(data: bytes, extension: str) -> str:
    if len(data) > _MAX_STICKER_SOURCE_BYTES:
        raise ValueError("sticker source is larger than 15 MB")
    root = whatsapp._media_roots()[0]
    os.makedirs(root, exist_ok=True)
    dest = os.path.join(root, f"sticker-{uuid.uuid4().hex[:8]}{extension}")
    with open(dest, "wb") as fh:
        fh.write(data)
    return dest


def _stage_sticker_path(path: str) -> tuple[str, bool]:
    if err := whatsapp._check_server_path(path, "media_path"):
        raise FileNotFoundError(err + " Send the image with image_base64 or image_url instead.")
    real = os.path.realpath(os.path.expanduser(path))
    if not os.path.isfile(real):
        raise FileNotFoundError(f"File not found on the machine running this MCP server: {path}")
    extension = os.path.splitext(real)[1].lower()
    if extension not in _STICKER_EXTENSIONS:
        raise ValueError("sticker source must be png, jpeg, webp, gif, mp4, webm or mov")
    if os.path.getsize(real) > _MAX_STICKER_SOURCE_BYTES:
        raise ValueError("sticker source is larger than 15 MB")
    for root in whatsapp._media_roots():
        if real == root or real.startswith(root + os.sep):
            return real, False
    root = whatsapp._media_roots()[0]
    os.makedirs(root, exist_ok=True)
    dest = os.path.join(root, f"sticker-{uuid.uuid4().hex[:8]}{extension}")
    shutil.copyfile(real, dest)
    return dest, True


def send_sticker(
    recipient: str,
    media_path: str | None = None,
    image_base64: str | None = None,
    image_url: str | None = None,
) -> dict[str, Any]:
    sources = [s for s in (media_path, image_base64, image_url) if s]
    if not recipient or len(sources) != 1:
        return _error("recipient and exactly one of media_path, image_base64 or image_url are required")
    staged, temporary = None, True
    try:
        if media_path:
            staged, temporary = _stage_sticker_path(media_path)
        else:
            if image_base64:
                raw = image_base64.split(",", 1)[1] if image_base64.startswith("data:") else image_base64
                try:
                    data = base64.b64decode(raw, validate=False)
                except binascii.Error as e:
                    return _error(f"image_base64 is not valid base64: {e}")
            else:
                data = whatsapp._fetch_image_url(image_url)
            extension = _sniff_extension(data)
            if not extension:
                return _error("image must be png, jpeg, webp or gif")
            staged = _write_staged(data, extension)
        return _post("send-sticker", {"recipient": recipient, "media_path": staged}, timeout=120)
    except (ValueError, OSError, requests.RequestException) as e:
        return _error(f"Could not prepare the sticker: {e}")
    finally:
        if staged and temporary:
            try:
                os.remove(staged)
            except OSError:
                pass


def parse_time(value: str, field: str) -> int:
    """ISO 8601 date/time (naive = WHATSAPP_TIMEZONE, else the server's local time) or unix seconds."""
    value = (value or "").strip()
    if not value:
        raise ValueError(f"{field} is required")
    if value.isdigit():
        return int(value)
    try:
        moment = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as e:
        raise ValueError(f"{field} must be ISO 8601 like 2026-12-20T19:30 or unix seconds") from e
    if moment.tzinfo is None:
        tz = whatsapp.DISPLAY_TZ
        moment = moment.replace(tzinfo=tz) if tz else moment.astimezone()
    return int(moment.timestamp())


def send_event(
    recipient: str,
    name: str,
    start_time: str,
    end_time: str = "",
    description: str = "",
    location_name: str = "",
    location_address: str = "",
    latitude: float | None = None,
    longitude: float | None = None,
    join_link: str = "",
    allow_extra_guests: bool = False,
    call_type: str = "",
    schedule_call: bool = False,
    reminder_minutes: int = 0,
) -> dict[str, Any]:
    if not recipient or not name.strip():
        return _error("recipient and name are required")
    try:
        start = parse_time(start_time, "start_time")
        end = parse_time(end_time, "end_time") if end_time else 0
    except ValueError as e:
        return _error(str(e))
    payload: dict[str, Any] = {
        "recipient": recipient,
        "name": name.strip(),
        "description": description,
        "start_time": start,
        "end_time": end,
        "location_name": location_name,
        "location_address": location_address,
        "join_link": join_link,
        "extra_guests_allowed": allow_extra_guests,
        "call_type": (call_type or "").strip().lower(),
        "schedule_call": schedule_call,
        "reminder_minutes": reminder_minutes,
    }
    if latitude is not None and longitude is not None:
        payload["latitude"], payload["longitude"] = latitude, longitude
    return _post("send-event", payload)


def event_responses(message_id: str) -> dict[str, Any]:
    if not message_id:
        return _error("message_id is required")
    result = _get("event-responses", {"message_id": message_id})
    if result.get("success"):
        result["responses"] = {
            answer: [_voter_label(u) for u in users or []] for answer, users in (result.get("responses") or {}).items()
        }
    return result


def amount_to_cents(amount: float | str | None) -> int:
    if amount in (None, ""):
        return 0
    try:
        value = Decimal(str(amount).replace(",", "."))
    except InvalidOperation as e:
        raise ValueError("amount must be a number in reais, like 19.90") from e
    if value < 0:
        raise ValueError("amount cannot be negative")
    return int((value * 100).quantize(Decimal("1"), rounding=ROUND_HALF_UP))


def send_pix(
    recipient: str,
    key: str,
    key_type: str,
    merchant_name: str,
    amount: float | str | None = None,
    description: str = "",
    city: str = "",
    txid: str = "",
    mode: str = "card",
) -> dict[str, Any]:
    if not recipient:
        return _error("recipient is required")
    try:
        cents = amount_to_cents(amount)
    except ValueError as e:
        return _error(str(e))
    payload = {
        "recipient": recipient,
        "key": key,
        "key_type": key_type,
        "merchant_name": merchant_name,
        "amount_cents": cents,
        "description": description,
        "city": city,
        "txid": txid,
        "mode": mode,
    }
    return _post("send-pix", payload)
