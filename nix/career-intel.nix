{
  lib,
  python3Packages,
  ruff,
  # Adds JobSpy for the optional Indeed/Glassdoor source. It stays off at runtime
  # unless the config also sets [jobspy] enabled = true.
  withJobSpy ? false,
}:

python3Packages.buildPythonApplication {
  pname = "career-intel";
  version = "0.1.0";
  pyproject = true;

  src = lib.fileset.toSource {
    root = ../tools/career-intel;
    fileset = lib.fileset.unions [
      ../tools/career-intel/pyproject.toml
      ../tools/career-intel/src
      ../tools/career-intel/tests
      # The tests read the skill: its commands must carry no sender text.
      ../tools/career-intel/skill
    ];
  };

  build-system = [ python3Packages.setuptools ];

  # PyYAML reads the profile notes' frontmatter; everything else is the standard library.
  dependencies = [
    python3Packages.pyyaml
  ]
  ++ lib.optionals withJobSpy [ python3Packages.python-jobspy ];

  nativeCheckInputs = [ ruff ];

  # Tests replay recorded fixtures through a fake transport: no network needed.
  checkPhase = ''
    runHook preCheck
    ruff check --no-cache .
    ruff format --no-cache --check .
    PYTHONPATH="src:tests:$PYTHONPATH" python -m unittest discover -s tests
    runHook postCheck
  '';

  meta = {
    description = "Read-only job posting resolver, grounded extraction store and profile matcher for the zap-bridge bot";
    homepage = "https://github.com/v1cferr/zap-bridge";
    mainProgram = "career-intel";
    platforms = lib.platforms.linux;
  };
}
