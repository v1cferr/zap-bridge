# Options and the systemd [Service] section shared by the home-manager and NixOS modules.
self:
{ lib, pkgs, ... }:
let
  inherit (lib) mkOption mkEnableOption types;
in
{
  options = {
    enable = mkEnableOption "zap-bridge, the WhatsApp group bridge for an Orca bot";

    package = mkOption {
      type = types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      defaultText = lib.literalExpression "zap-bridge.packages.\${system}.default";
      description = "The zap-bridge package to run.";
    };

    configFile = mkOption {
      type = types.nullOr types.str;
      default = null;
      example = "/home/me/.config/zap-bridge/config.toml";
      description = ''
        Path to config.toml. A string on purpose: the file holds the webhook secret
        and must not be copied into the world-readable Nix store. When null,
        zap-bridge uses $XDG_CONFIG_HOME/zap-bridge/config.toml.
      '';
    };

    environmentFile = mkOption {
      type = types.nullOr types.str;
      default = null;
      example = "/home/me/.config/zap-bridge/env";
      description = ''
        Optional systemd EnvironmentFile, typically holding
        ZAP_BRIDGE_WEBHOOK_URL=..., so the secret can stay out of config.toml.
        A leading "-" makes the file optional.
      '';
    };

    whisperModel = mkOption {
      type = types.nullOr types.str;
      default = null;
      example = "/home/me/.local/state/zap-bridge/models/ggml-small.bin";
      description = ''
        Path to a whisper.cpp ggml model used to transcribe audio and video. Exported to
        the service as ZAP_BRIDGE_WHISPER_MODEL, which overrides whisper_model in
        config.toml. A string, so a large model is not copied into the Nix store.
        When null (and config.toml sets none), media gets no transcripts.
      '';
    };

    logLevel = mkOption {
      type = types.enum [
        "DEBUG"
        "INFO"
        "WARN"
        "ERROR"
      ];
      default = "INFO";
      description = "whatsmeow log level.";
    };
  };

  # Build the [Service] section from the module's config.
  serviceConfig =
    cfg:
    {
      ExecStart = lib.escapeShellArgs (
        [
          (lib.getExe cfg.package)
          "run"
          "-log-level"
          cfg.logLevel
        ]
        ++ lib.optionals (cfg.configFile != null) [
          "-config"
          cfg.configFile
        ]
      );
      # Restart after crashes, but slowly: whatsmeow already reconnects by itself,
      # and fast restart loops (rapid connect/disconnect) raise WhatsApp ban risk.
      Restart = "on-failure";
      RestartSec = 60;
      # Exit 3 = logged out or session replaced: needs `zap-bridge login`, not a restart.
      RestartPreventExitStatus = 3;
      NoNewPrivileges = true;
      PrivateTmp = true;
      UMask = "0077";
    }
    // lib.optionalAttrs (cfg.environmentFile != null) { EnvironmentFile = cfg.environmentFile; }
    // lib.optionalAttrs (cfg.whisperModel != null) {
      Environment = "ZAP_BRIDGE_WHISPER_MODEL=${cfg.whisperModel}";
    };

  unitConfig = {
    Description = "zap-bridge WhatsApp group bridge";
    Documentation = "https://github.com/v1cferr/zap-bridge";
    # At most 5 starts in 30 minutes, then stay down until someone looks.
    StartLimitIntervalSec = 1800;
    StartLimitBurst = 5;
  };
}
