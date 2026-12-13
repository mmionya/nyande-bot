"""Run with: python3 internal/downloader/instagram_photos_test.py"""

from yt_dlp import YoutubeDL

from instagram_photos import InstagramPhotosIE


with YoutubeDL({
    "quiet": True,
    "format": "bv*+ba/b",
    "format_sort": ["hasvid", "res", "fps", "vcodec:h264", "acodec:aac", "ext:mp4:m4a"],
}) as ydl:
    extractor = InstagramPhotosIE(ydl)
    product = {
        "pk": "1000000000000000001",
        "media_type": 1,
        "image_versions2": {"candidates": [
            {"url": "https://example.org/large.jpg", "width": 1440, "height": 1800},
            {"url": "https://example.org/small.jpg", "width": 240, "height": 300},
            {"url": "https://example.org/invalid.mp4", "width": 2000, "height": 2000},
        ]},
    }
    info = extractor._extract_product_media(product)
    assert len(info["formats"]) == 1
    assert info["formats"][0]["url"] == "https://example.org/large.jpg"
    selected = ydl.process_ie_result({"title": "photo", **info}, download=False)
    assert selected["url"] == "https://example.org/large.jpg"
    assert selected["ext"] == "jpg"

    # GraphQL currently omits candidate dimensions and sends the original first.
    original = extractor._extract_product_media({
        **product,
        "original_width": 1440,
        "original_height": 1800,
        "image_versions2": {"candidates": [
            {"url": "https://example.org/original.webp"},
            {"url": "https://example.org/resized.webp?stp=dst-webp_s150x150"},
        ]},
    })
    assert original["formats"][0]["url"] == "https://example.org/original.webp"
    assert original["formats"][0]["ext"] == "webp"
    tied = extractor._extract_product_media({
        **product,
        "image_versions2": {"candidates": [
            {"url": "https://example.org/first.jpg", "width": 1080, "height": 1080},
            {"url": "https://example.org/second.jpg", "width": 1080, "height": 1080},
        ]},
    })
    assert tied["formats"][0]["url"] == "https://example.org/first.jpg"

    for media_type in (2, None):
        assert not extractor._extract_product_media({
            **product, "media_type": media_type,
        })["formats"], "A video cover or unknown media must not become a photo"

    video_product = {
        **product,
        "media_type": 2,
        "video_versions": [{"url": "https://example.org/video.mp4", "type": 101}],
    }
    video = extractor._extract_product_media(video_product)
    assert [item["url"] for item in video["formats"]] == ["https://example.org/video.mp4"]
    carousel = extractor._extract_product({"carousel_media": [
        product, video_product, {
            **product,
            "image_versions2": {"candidates": [{"url": "https://example.org/last.jpg"}]},
        },
    ]}, get_comments=False)
    assert [entry["formats"][0]["url"] for entry in carousel["entries"]] == [
        "https://example.org/large.jpg", "https://example.org/video.mp4", "https://example.org/last.jpg",
    ]
    # Instagram serves JPEG bytes at .heic URLs; Go checks downloaded bytes.
    image_extensions = ("heic", "heif", "avif")
    carousel = extractor._extract_product({"carousel_media": [{
        **product,
        "pk": str(1000000000000000001 + index),
        "original_width": 1440,
        "original_height": 1800,
        "image_versions2": {"candidates": [
            {"url": f"https://example.org/{index}.{ext}?size=original"},
            {"url": f"https://example.org/{index}.{ext}?size=150"},
        ]},
    } for index, ext in enumerate(image_extensions)]}, get_comments=False)
    for index, (entry, ext) in enumerate(zip(carousel["entries"], image_extensions, strict=True)):
        selected = ydl.process_ie_result({**entry, "title": "photo"}, download=False)
        assert selected["url"] == f"https://example.org/{index}.{ext}?size=original"
        assert selected["ext"] == ext
    for candidates in ([], [{"url": "https://example.org/invalid.mp4"}], [{"url": "invalid"}]):
        assert not extractor._extract_product_media({
            **product, "image_versions2": {"candidates": candidates},
        })["formats"]

    def select_reel(formats):
        return ydl.process_ie_result({
            "id": "reel",
            "title": "reel",
            "formats": formats,
        }, download=False)

    portrait_reel = select_reel([
        {"format_id": "low", "url": "https://example.org/540.mp4", "ext": "mp4", "width": 540, "height": 960, "vcodec": "avc1", "acodec": "mp4a"},
        {"format_id": "hd", "url": "https://example.org/1080.mp4", "ext": "mp4", "width": 1080, "height": 1920, "vcodec": "avc1", "acodec": "mp4a"},
        {"format_id": "sd", "url": "https://example.org/360.mp4", "ext": "mp4", "width": 360, "height": 640, "vcodec": "avc1", "acodec": "mp4a"},
    ])
    assert portrait_reel["format_id"] == "hd"

    equal_res = select_reel([
        {"format_id": "vp9", "url": "https://example.org/vp9.mp4", "ext": "mp4", "width": 1080, "height": 1920, "vcodec": "vp09.00.40.08", "acodec": "none"},
        {"format_id": "h264", "url": "https://example.org/h264.mp4", "ext": "mp4", "width": 1080, "height": 1920, "vcodec": "avc1.64002A", "acodec": "none"},
        {"format_id": "audio", "url": "https://example.org/audio.m4a", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2"},
    ])
    assert equal_res["format_id"] == "h264+audio"

    higher_res_vp9 = select_reel([
        {"format_id": "vp9_1080", "url": "https://example.org/vp9_1080.mp4", "ext": "mp4", "width": 1080, "height": 1920, "vcodec": "vp09.00.40.08", "acodec": "none"},
        {"format_id": "h264_720", "url": "https://example.org/h264_720.mp4", "ext": "mp4", "width": 720, "height": 1280, "vcodec": "avc1.64001F", "acodec": "none"},
        {"format_id": "audio", "url": "https://example.org/audio.m4a", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2"},
    ])
    assert higher_res_vp9["format_id"] == "vp9_1080+audio"

    uhd_reel = select_reel([
        {"format_id": "p1080", "url": "https://example.org/1080.mp4", "ext": "mp4", "width": 1080, "height": 1920, "vcodec": "avc1.64002A", "acodec": "none"},
        {"format_id": "p2160", "url": "https://example.org/2160.mp4", "ext": "mp4", "width": 2160, "height": 3840, "vcodec": "avc1.640033", "acodec": "none"},
        {"format_id": "audio", "url": "https://example.org/audio.m4a", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2"},
    ])
    assert uhd_reel["format_id"] == "p2160+audio"
