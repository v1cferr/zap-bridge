{
  description = "zap-bridge: WhatsApp group bridge for an Orca bot";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAllSystems (pkgs: {
        zap-bridge = pkgs.callPackage ./nix/package.nix { };
        # Career Intelligence CLI the bot's career-intel skill calls. Not a service.
        career-intel = pkgs.callPackage ./nix/career-intel.nix { };
        default = self.packages.${pkgs.stdenv.hostPlatform.system}.zap-bridge;
      });

      # `nix flake check` builds the package, which runs its lint and test suite.
      checks = forAllSystems (pkgs: {
        inherit (self.packages.${pkgs.stdenv.hostPlatform.system}) career-intel;
      });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.gopls
            pkgs.markdownlint-cli2
            (pkgs.python3.withPackages (ps: [ ps.pyyaml ]))
            pkgs.ruff
          ];
          env.CGO_ENABLED = "0";
        };
      });

      homeManagerModules.default = import ./nix/hm-module.nix self;
      nixosModules.default = import ./nix/nixos-module.nix self;

      formatter = forAllSystems (pkgs: pkgs.nixfmt);
    };
}
