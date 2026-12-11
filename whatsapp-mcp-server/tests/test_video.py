"""Tests for video transcription and key frame selection."""

import sqlite3

import pytest

import video


def test_format_time():
    assert video.format_time(5) == "00:05"
    assert video.format_time(125.9) == "02:05"
    assert video.format_time(3725) == "1:02:05"


def test_is_video():
    assert video.is_video("/x/clip.MP4")
    assert not video.is_video("/x/note.ogg")


@pytest.mark.parametrize("value", [0, 17, True, "8"])
def test_validate_max_frames_rejects(value):
    with pytest.raises(video.VideoError):
        video.validate_max_frames(value)


def test_render_transcript_prefixes_times():
    segments = [{"start": 0.0, "text": " Oi  pessoal"}, {"start": 65.2, "text": "tudo bem"}]
    assert video.render_transcript(segments) == "[00:00] Oi pessoal\n[01:05] tudo bem"


def test_pick_times_caps_scene_changes_and_keeps_first_frame():
    times = video.pick_times([float(i) for i in range(1, 40)], 60.0, 8)
    assert len(times) == 8
    assert times[0] == 1.0
    assert all(b - a >= video.MIN_GAP for a, b in zip(times, times[1:]))


def test_pick_times_fills_static_video_evenly():
    times = video.pick_times([], 30.0, 8)
    assert times[0] == 1.0
    assert 3 <= len(times) <= 8
    assert times == sorted(times)


def test_pick_times_single_frame():
    assert video.pick_times([3.0, 9.0], 20.0, 1) == [1.0]


def test_store_and_read_video_transcript(tmp_path):
    db = str(tmp_path / "m.db")
    connection = sqlite3.connect(db)
    connection.execute("CREATE TABLE messages (id TEXT, chat_jid TEXT, content TEXT, media_type TEXT)")
    connection.execute("INSERT INTO messages VALUES ('a', 'c', '', 'video')")
    connection.execute("INSERT INTO messages VALUES ('b', 'c', 'texto humano', 'video')")
    connection.commit()
    connection.close()
    assert video.stored_video_transcript(db, "a", "c") is None
    assert video.store_video_transcript(db, "a", "c", "[00:00] oi", "large-v3-turbo")
    assert "[00:00] oi" in video.stored_video_transcript(db, "a", "c")
    assert not video.store_video_transcript(db, "b", "c", "[00:00] oi", "large-v3-turbo")
