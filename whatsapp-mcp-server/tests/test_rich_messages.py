import base64
import os

import pytest

import main
import rich_messages
import whatsapp

PNG = b"\x89PNG\r\n\x1a\n" + b"0" * 20


def _fake_bridge(monkeypatch, status=200, body=None):
    calls = []

    def fake(endpoint, payload, timeout=60):
        calls.append((endpoint, payload))
        return status, body if body is not None else {"success": True, "message": "sent", "id": "ID1"}

    monkeypatch.setattr(whatsapp, "_bridge_post_json", fake)
    return calls


class _Response:
    def __init__(self, status, body):
        self.status_code = status
        self._body = body
        self.text = str(body)

    def json(self):
        return self._body


def test_poll_single_choice_by_default(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    out = rich_messages.send_poll("5585999990000", " Qual dia? ", ["Seg", " ", "Ter "])
    assert out["id"] == "ID1"
    assert calls == [
        (
            "send-poll",
            {
                "recipient": "5585999990000",
                "name": "Qual dia?",
                "options": ["Seg", "Ter"],
                "selectable_count": 1,
                "hide_voter_names": False,
                "end_time": 0,
                "allow_add_option": False,
            },
        )
    ]


def test_poll_multiple_choice(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    rich_messages.send_poll("1@g.us", "Cores", ["A", "B", "C"], allow_multiple=True)
    assert calls[0][1]["selectable_count"] == 0


def test_poll_app_options(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    rich_messages.send_poll(
        "1@g.us", "Q", ["A", "B"], hide_voter_names=True, end_time="2026-12-20T19:30", allow_add_option=True
    )
    payload = calls[0][1]
    assert payload["hide_voter_names"] and payload["allow_add_option"] and payload["end_time"] == 1797795000


def test_poll_bad_deadline_is_not_sent(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    assert rich_messages.send_poll("1@g.us", "Q", ["A", "B"], end_time="sexta")["success"] is False
    assert calls == []


def test_event_call_and_reminder(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    rich_messages.send_event("1@g.us", "Call", "1797795000", call_type="Video", schedule_call=True, reminder_minutes=30)
    payload = calls[0][1]
    assert payload["call_type"] == "video" and payload["schedule_call"] and payload["reminder_minutes"] == 30


def test_poll_requires_question(monkeypatch):
    assert rich_messages.send_poll("1@g.us", " ", ["A", "B"])["success"] is False


def test_bridge_error_is_reported(monkeypatch):
    _fake_bridge(monkeypatch, status=400, body={"message": "a poll needs 2 to 12 distinct options"})
    out = rich_messages.send_poll("1@g.us", "Q", ["A"])
    assert out == {"success": False, "message": "a poll needs 2 to 12 distinct options"}


def test_poll_results_names_voters(monkeypatch):
    body = {"name": "Q", "options": [{"name": "A", "votes": 1, "voters": ["5585999990000"]}], "total_voters": 1}
    monkeypatch.setattr(rich_messages.requests, "get", lambda *a, **k: _Response(200, body))
    monkeypatch.setattr(whatsapp, "get_sender_name", lambda jid: "Ana")
    out = rich_messages.poll_results("P1")
    assert out["success"] is True
    assert out["options"][0]["voters"] == [{"jid": "5585999990000@s.whatsapp.net", "name": "Ana"}]


def test_poll_results_not_found(monkeypatch):
    monkeypatch.setattr(rich_messages.requests, "get", lambda *a, **k: _Response(404, {"error": "poll P9 not found"}))
    assert rich_messages.poll_results("P9") == {"success": False, "message": "poll P9 not found"}


def test_contacts_payload(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    rich_messages.send_contacts("1@g.us", [{"name": " Ana ", "phone": "5585999990000", "email": "a@b.c"}])
    assert calls[0][1]["contacts"] == [{"name": "Ana", "phone": "5585999990000", "organization": "", "email": "a@b.c"}]


def test_contacts_must_be_objects(monkeypatch):
    assert rich_messages.send_contacts("1@g.us", ["Ana"])["success"] is False


def test_sticker_from_base64_is_staged_and_removed(tmp_path, monkeypatch):
    monkeypatch.setenv("WHATSAPP_MEDIA_ROOTS", str(tmp_path))
    seen = {}

    def fake(endpoint, payload, timeout=60):
        seen["path"] = payload["media_path"]
        seen["exists"] = os.path.isfile(payload["media_path"])
        return 200, {"success": True, "message": "sticker sent", "id": "S1"}

    monkeypatch.setattr(whatsapp, "_bridge_post_json", fake)
    out = rich_messages.send_sticker("1@g.us", image_base64=base64.b64encode(PNG).decode())
    assert out["id"] == "S1"
    assert seen["exists"] and seen["path"].endswith(".png")
    assert not os.path.exists(seen["path"])


def test_sticker_path_inside_root_is_kept(tmp_path, monkeypatch):
    monkeypatch.setenv("WHATSAPP_MEDIA_ROOTS", str(tmp_path))
    source = tmp_path / "anim.gif"
    source.write_bytes(b"GIF89a" + b"0" * 10)
    calls = _fake_bridge(monkeypatch)
    rich_messages.send_sticker("1@g.us", media_path=str(source))
    assert calls[0][1]["media_path"] == os.path.realpath(source)
    assert source.exists()


def test_sticker_rejects_unknown_type(tmp_path, monkeypatch):
    source = tmp_path / "notes.txt"
    source.write_text("x")
    assert rich_messages.send_sticker("1@g.us", media_path=str(source))["success"] is False


def test_sticker_needs_exactly_one_source():
    assert rich_messages.send_sticker("1@g.us")["success"] is False
    assert rich_messages.send_sticker("1@g.us", media_path="a.png", image_url="https://x/y.png")["success"] is False


def test_parse_time_naive_uses_display_tz():
    assert rich_messages.parse_time("2026-12-20T19:30", "start_time") == 1797795000
    assert rich_messages.parse_time("2026-12-20T19:30-03:00", "start_time") == 1797805800
    assert rich_messages.parse_time("1797795000", "start_time") == 1797795000
    with pytest.raises(ValueError):
        rich_messages.parse_time("amanhã", "start_time")


def test_event_payload(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    rich_messages.send_event("1@g.us", "Reunião", "1797795000", location_name="Loja", latitude=-3.7, longitude=-38.5)
    payload = calls[0][1]
    assert payload["start_time"] == 1797795000 and payload["end_time"] == 0
    assert payload["latitude"] == -3.7 and payload["location_name"] == "Loja"


def test_event_bad_time_is_not_sent(monkeypatch):
    calls = _fake_bridge(monkeypatch)
    assert rich_messages.send_event("1@g.us", "X", "depois")["success"] is False
    assert calls == []


@pytest.mark.parametrize(
    ("amount", "cents"), [(None, 0), (19.9, 1990), ("19,90", 1990), ("0.005", 1), (1234.56, 123456)]
)
def test_amount_to_cents(amount, cents):
    assert rich_messages.amount_to_cents(amount) == cents


def test_amount_rejects_garbage():
    with pytest.raises(ValueError):
        rich_messages.amount_to_cents("dez")
    with pytest.raises(ValueError):
        rich_messages.amount_to_cents(-1)


def test_pix_payload(monkeypatch):
    calls = _fake_bridge(monkeypatch, body={"success": True, "message": "pix sent", "id": "X", "br_code": "000201"})
    out = rich_messages.send_pix(
        "5585999990000", "a@b.com", "email", "Loja", 19.9, "Pedido 7", "Fortaleza", mode="both"
    )
    assert out["br_code"] == "000201"
    assert calls[0] == (
        "send-pix",
        {
            "recipient": "5585999990000",
            "key": "a@b.com",
            "key_type": "email",
            "merchant_name": "Loja",
            "amount_cents": 1990,
            "description": "Pedido 7",
            "city": "Fortaleza",
            "txid": "",
            "mode": "both",
        },
    )


def test_tools_are_registered():
    names = {t.name for t in main.mcp._tool_manager.list_tools()}
    assert {
        "send_poll",
        "get_poll_results",
        "send_contact",
        "send_sticker",
        "send_event",
        "get_event_responses",
        "send_pix",
    } <= names
