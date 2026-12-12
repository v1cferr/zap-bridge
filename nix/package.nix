{
  lib,
  buildGoModule,
  makeWrapper,
  ffmpeg-headless,
  whisper-cpp,
  # Put ffmpeg/ffprobe and whisper-cli on the binary's PATH for media processing
  # (video frames, audio transcripts). Override with false for a bare binary.
  withMediaTools ? true,
}:

buildGoModule {
  pname = "zap-bridge";
  version = "0.1.0";

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ];
  };

  vendorHash = "sha256-atl0n7dqS7S9uc/bZlcA/2Zvxzzz2k9oUXxePy9R4hw=";

  subPackages = [ "cmd/zap-bridge" ];

  nativeBuildInputs = lib.optionals withMediaTools [ makeWrapper ];
  # Prefix, not set: a PATH that already has other versions still finds these first.
  postFixup = lib.optionalString withMediaTools ''
    wrapProgram $out/bin/zap-bridge \
      --prefix PATH : ${
        lib.makeBinPath [
          ffmpeg-headless
          whisper-cpp
        ]
      }
  '';
  # Pure-Go SQLite (modernc): no C toolchain needed, static binary.
  env.CGO_ENABLED = 0;
  ldflags = [
    "-s"
    "-w"
  ];

  meta = {
    description = "WhatsApp group bridge that lets an Orca bot read group messages and answer when called";
    homepage = "https://github.com/v1cferr/zap-bridge";
    mainProgram = "zap-bridge";
    platforms = lib.platforms.linux;
  };
}
