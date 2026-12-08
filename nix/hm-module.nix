# home-manager module: services.zap-bridge as a systemd user service.
self:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  shared = import ./options.nix self { inherit lib pkgs; };
  cfg = config.services.zap-bridge;
in
{
  options.services.zap-bridge = shared.options;

  config = lib.mkIf cfg.enable {
    home.packages = [ cfg.package ];

    systemd.user.services.zap-bridge = {
      Unit = shared.unitConfig;
      Service = shared.serviceConfig cfg;
      Install.WantedBy = [ "default.target" ];
    };
  };
}
