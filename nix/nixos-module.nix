# NixOS module: services.zap-bridge as a systemd *user* unit, started only for
# services.zap-bridge.user (so it runs with that user's XDG config and state dirs).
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
  options.services.zap-bridge = shared.options // {
    user = lib.mkOption {
      type = lib.types.str;
      example = "me";
      description = "The user whose systemd user manager runs zap-bridge.";
    };
  };

  config = lib.mkIf cfg.enable {
    environment.systemPackages = [ cfg.package ];

    systemd.user.services.zap-bridge = {
      unitConfig = shared.unitConfig // {
        ConditionUser = cfg.user;
      };
      serviceConfig = shared.serviceConfig cfg;
      wantedBy = [ "default.target" ];
    };
  };
}
