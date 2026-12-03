"""Media acceptance through the installed server, CLI and native Preview helper."""

import base64
import hashlib
import json
from pathlib import PurePosixPath
import re
import struct

from package_acceptance import ROOT, require, sha256


def preview_assets(test, location):
    # This committed, licensed five-minute Demo excerpt is fixture data, not remote helper source.
    video = ROOT / "internal/demo/assets/big-buck-bunny.mp4"
    require(sha256(video) == "9414ee60a0156893a9d2e4d7861969d743a061e39377989d56969d8b0de50fed",
            "The reviewed Preview video fixture changed.")
    directory = test.root + "/fixtures/source/preview"
    test.remote(["mkdir", directory])
    test.upload([video], directory)
    image_name = "image\\name.png"
    test.write(directory + "/" + image_name, base64.b64decode(
        "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="))
    settings = test.one("settings", "preview")
    original_settings = json.dumps(settings)
    video_options = next(item["video"] for item in settings["generators"] if "video" in item)
    require((video_options["timeline_width"], video_options["timeline_height"], video_options["timeline_max_frames"])
            == (320, 180, 30), "Default video Preview dimensions or frame count changed.")
    settings.update(enabled=True, command=test.install + "/yatm-preview")
    for generator in settings["generators"]:
        options = generator.get("image") or generator.get("video")
        options["format"] = "png"

    def save_settings():
        path = test.root + "/preview-settings.json"
        test.write(path, json.dumps(settings).encode() + b"\n")
        test.one("settings", "preview", "--preview-json", path)

    def generate(policy):
        job = test.one("preview", "create", "--location", location + ":preview", "--preview-policy", policy)["job"]
        test.wait_job(job)

    def assets(name):
        reply = test.one("preview", "get", "--location-id", location, "--path", "preview/" + name)
        require(reply.get("availability") == "PREVIEW_AVAILABILITY_READY", "Preview was not available after generation.")
        contents = {}
        for asset in reply.get("assets", []):
            require(asset["role"] not in contents and asset["url"].startswith("/files/preview?"), "Invalid Preview asset identity.")
            data = test.remote(["curl", "--fail", "--silent", test.url + asset["url"]]).stdout
            if asset["media_type"] == "image/png":
                require(len(data) >= 24 and data[:8] == b"\x89PNG\r\n\x1a\n" and data[12:16] == b"IHDR",
                        "Preview HTTP response is not the declared PNG.")
                require(struct.unpack(">II", data[16:24]) == (asset["width_px"], asset["height_px"]),
                        "Preview metadata does not match its encoded dimensions.")
            contents[asset["role"]] = (asset, data)
        return contents

    save_settings()
    capabilities = test.one("preview", "capabilities")
    require(capabilities.get("available") and {"image", "video"}.issubset(capabilities.get("input_extensions_by_kind", {})),
            "Installed native helper did not report image and video support.")
    generate("missing-only")
    image = assets(image_name)
    require(set(image) == {"thumbnail"} and image["thumbnail"][0]["media_type"] == "image/png",
            "Literal-path image Preview omitted its thumbnail.")
    first = assets(video.name)
    require(set(first) == {"poster", "timeline", "timeline-map"}, "Video Preview omitted a required asset.")
    timeline, _ = first["timeline"]
    require((timeline["width_px"], timeline["height_px"]) == (3200, 540), "Video Preview did not contain thirty 320x180 frames.")
    mapping = first["timeline-map"][1].decode()
    cues = re.findall(r"(\d\d:\d\d:\d\d\.\d+) --> (\d\d:\d\d:\d\d\.\d+)", mapping)
    cells = [tuple(map(int, cell)) for cell in re.findall(r"#xywh=(\d+),(\d+),(\d+),(\d+)", mapping)]
    require(mapping.startswith("WEBVTT") and len(cues) == 30 and len(set(cells)) == 30
            and all(width == 320 and height == 180 and x + width <= 3200 and y + height <= 540
                    for x, y, width, height in cells), "Video timeline did not expose thirty bounded frames.")
    require(cues[0][0] == "00:00:00.000" and cues[-1][1] == "00:05:00.000",
            "Video timeline did not span the full five-minute fixture.")

    # Missing-only keeps the existing bytes; explicit regeneration applies the new output settings.
    video_options.update(timeline_width=160, timeline_height=90)
    save_settings()
    generate("missing-only")
    unchanged = assets(video.name)
    require({role: item[1] for role, item in unchanged.items()} == {role: item[1] for role, item in first.items()},
            "Missing-only unexpectedly replaced existing Preview assets.")
    generate("regenerate-all")
    regenerated = assets(video.name)
    require((regenerated["timeline"][0]["width_px"], regenerated["timeline"][0]["height_px"]) == (1600, 270),
            "Explicit regeneration did not apply changed output settings.")
    settings = json.loads(original_settings)
    save_settings()
