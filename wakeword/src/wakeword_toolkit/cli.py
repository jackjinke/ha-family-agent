"""Command-line workflow for wake-word calibration, evaluation, and publication."""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

from .artifacts import write_artifact
from .calibration import calibrate, evaluate, load_calibration
from .hil import score_hil
from .labeler import add_labeler_command
from .manifest import export_manifest
from .multihead_train import add_training_command
from .recipe import load_recipe
from .stream_scoring import add_stream_commands


def _parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="wakeword-toolkit", description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    def command(name, help_text, *inputs, output_help="new JSON artifact path"):
        sub = commands.add_parser(name, help=help_text)
        sub.add_argument("recipe", type=Path, help="wake-word recipe YAML")
        for arg, help_value in inputs:
            sub.add_argument(arg, type=Path, help=help_value)
        if name != "validate-recipe":
            sub.add_argument("--output", type=Path, required=True, help=output_help)
        return sub

    command("validate-recipe", "validate the complete recipe")
    validation = ("validation", "validation inference traces JSON")
    calibration = ("calibration", "frozen validation calibration JSON")
    selection = command("calibrate", "select q and w from validation traces", validation)
    selection.add_argument("--testing-sha256", required=True, help="detached SHA-256 seal of the unopened test JSON")
    command("evaluate", "score the sealed testing split once", validation, calibration,
            ("testing", "sealed testing inference traces JSON"))
    command("hil-score", "score timestamped physical benchmark or soak telemetry", calibration,
            ("capture", "HIL playback windows and serial capture JSON"))
    command("export-manifest", "publish the evaluated model and its ESPHome manifest", calibration,
            ("evaluation", "passing held-out evaluation JSON"), ("model", "evaluated microWakeWord model"),
            output_help="new deployment directory")
    add_training_command(commands)
    add_stream_commands(commands)
    add_labeler_command(commands)
    return parser


def main(argv: list[str] | None = None) -> int:
    args = _parser().parse_args(argv)
    try:
        if hasattr(args, "action"):
            return args.action(args)
        recipe = load_recipe(args.recipe)
        if args.command == "validate-recipe":
            print(f"Valid recipe: {recipe.phrase} ({recipe.language}), sha256={recipe.sha256}")
            return 0
        if args.command == "calibrate":
            result = calibrate(recipe, args.validation, args.testing_sha256)
            write_artifact(args.output, result)
            print(f"Selected q={result['q']} w={result['w']} on validation: {args.output}")
            return 0
        calibration = load_calibration(recipe, args.calibration)
        if args.command == "export-manifest":
            export_manifest(recipe, calibration, args.evaluation, args.model, args.output)
            print(f"Exported ESPHome model and provenance: {args.output}")
            return 0
        if args.command == "evaluate":
            result = evaluate(recipe, args.validation, calibration, args.testing)
        else:
            result = score_hil(recipe, calibration, args.capture)
        write_artifact(args.output, result)
        print(f"{'PASS' if result['passed'] else 'FAIL'}: {args.output}")
        return 0 if result["passed"] else 1
    except (OSError, ValueError, ImportError) as error:
        print(f"wakeword-toolkit: {error}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
