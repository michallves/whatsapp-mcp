from unittest.mock import MagicMock, patch

import whatsapp


def _response(status: int, body: dict) -> MagicMock:
    response = MagicMock(status_code=status, text=str(body))
    response.json.return_value = body
    return response


def test_open_flow_posts_message_values_to_bridge():
    screen = {"screen": "SEAT_SCREEN", "fields": [{"name": "seat_selected", "type": "ChipsSelector"}]}
    with patch.object(whatsapp.requests, "post", return_value=_response(200, {"screen": screen})) as post:
        ok, result = whatsapp.open_flow(
            "558534026060@s.whatsapp.net", "2181662662702660", "tok", screen="SEAT_SCREEN", data={"passengers": 1}
        )
    assert ok
    assert result["screen"]["screen"] == "SEAT_SCREEN"
    assert post.call_args.args[0].endswith("/flow/open")
    body = post.call_args.kwargs["json"]
    assert body["flow_id"] == "2181662662702660"
    assert body["flow_token"] == "tok"
    assert body["data"] == {"passengers": 1}


def test_submit_flow_sends_form_and_message_reference():
    with patch.object(whatsapp.requests, "post", return_value=_response(200, {"completed": True})) as post:
        ok, result = whatsapp.submit_flow(
            "558534026060@s.whatsapp.net",
            "2181662662702660",
            "tok",
            "SEAT_SCREEN",
            form={"seat_selected": ["15"]},
            message_id="3AD6B0474D6E50CABD",
        )
    assert ok and result["completed"]
    assert post.call_args.args[0].endswith("/flow/submit")
    body = post.call_args.kwargs["json"]
    assert body["form"] == {"seat_selected": ["15"]}
    assert body["screen"] == "SEAT_SCREEN"
    assert body["message_id"] == "3AD6B0474D6E50CABD"


def test_flow_bridge_error_is_returned():
    with patch.object(
        whatsapp.requests, "post", return_value=_response(502, {"error": "required fields missing: nome"})
    ):
        ok, result = whatsapp.submit_flow("5585", "f", "tok", "A", form={})
    assert not ok
    assert "nome" in result["error"]


def test_flow_requires_ids():
    ok, result = whatsapp.open_flow("5585", "", "tok")
    assert not ok
    assert "flow_id" in result["error"]
