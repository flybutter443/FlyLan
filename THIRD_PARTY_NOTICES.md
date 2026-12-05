# Third-Party Notices

FlyLan itself is licensed under the **Apache License 2.0** (see [`LICENSE`](./LICENSE)).

## Bundled FFmpeg Binary (`third_party/ffmpeg/ffmpeg.exe`)

The optional prebuilt `third_party/ffmpeg/ffmpeg.exe` shipped for convenience with Windows agent packages is an **independent, unmodified external executable** launched by `flylan-agent.exe` as a separate subprocess over standard pipes (it is not statically or dynamically linked into FlyLan).

- **License**: GNU General Public License version 2 or later (**GPL-2.0-or-later**), because this build enables `libx264` (`--enable-gpl --enable-libx264`). See [`third_party/ffmpeg/LICENSE.GPLv2`](./third_party/ffmpeg/LICENSE.GPLv2).
- **Reproducible Build Script**: [`scripts/build-ffmpeg.sh`](./scripts/build-ffmpeg.sh)
- **Upstream Source Code**:
  - FFmpeg (`n8.1`): https://github.com/FFmpeg/FFmpeg
  - x264 (`stable`): https://code.videolan.org/videolan/x264
  - nv-codec-headers (`n12.1.14.0`): https://github.com/FFmpeg/nv-codec-headers
  - AMF headers (`v1.4.36`): https://github.com/GPUOpen-LibrariesAndSDKs/AMF

You may replace `ffmpeg.exe` with your own FFmpeg build (including an LGPL build without `libx264`) by pointing `-ffmpeg` at any compatible binary on Windows.
