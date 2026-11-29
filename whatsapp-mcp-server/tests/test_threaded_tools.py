import asyncio
import time

import main


def test_slow_tools_do_not_block_the_event_loop(monkeypatch):
    def slow_stored_transcript(db_path, message_id, chat_jid):
        time.sleep(0.5)
        return f"text {message_id}"

    monkeypatch.setattr(main.transcription, "stored_transcript", slow_stored_transcript)

    async def call_both():
        started = time.monotonic()
        await asyncio.gather(
            main.mcp.call_tool("transcribe_audio", {"message_id": "a", "chat_jid": "chat@g.us"}),
            main.mcp.call_tool("transcribe_audio", {"message_id": "b", "chat_jid": "chat@g.us"}),
        )
        return time.monotonic() - started

    assert asyncio.run(call_both()) < 0.9


def test_threaded_tools_keep_their_schema():
    tools = {tool.name: tool for tool in asyncio.run(main.mcp.list_tools())}
    for name in ("download_media", "view_media", "transcribe_audio", "transcribe_video"):
        assert "message_id" in tools[name].inputSchema["properties"]
        assert tools[name].description
