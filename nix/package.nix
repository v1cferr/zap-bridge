{ lib, buildGoModule }:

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

  vendorHash = "sha256-uniORKm8OpSU/veuavJLCkqRyJom/R4HHu2qEbW6vi4=";

  subPackages = [ "cmd/zap-bridge" ];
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
