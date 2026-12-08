"""Offline structural validation against the generated Router contract."""

from __future__ import annotations

import copy
import re
from datetime import date, datetime
from typing import Any

from jsonschema import Draft202012Validator, validators

from cli.context_bands import references_environment

from . import schema_document

_CONST = Draft202012Validator.VALIDATORS["const"]


def _const(validator, const, instance, schema):
    # The Router expands an environment reference to text before it decodes a
    # field, so a reference can stand for a text constant such as the "auto"
    # of a number-or-auto field. A number or boolean field takes no text.
    if (
        isinstance(const, str)
        and isinstance(instance, str)
        and references_environment(instance)
    ):
        return
    yield from _CONST(validator, const, instance, schema)


_Validator = validators.extend(Draft202012Validator, {"const": _const})


def _normalise_scalar(value: Any) -> Any:
    if isinstance(value, (date, datetime)):
        return value.isoformat()
    if isinstance(value, dict):
        return {key: _normalise_scalar(item) for key, item in value.items()}
    if isinstance(value, list):
        return [_normalise_scalar(item) for item in value]
    return value


def _decision_signal_types(rules: Any) -> set[str]:
    if not isinstance(rules, dict):
        return set()
    signal_type = rules.get("type")
    types = {signal_type} if isinstance(signal_type, str) else set()
    children = rules.get("conditions")
    if isinstance(children, list):
        for child in children:
            types.update(_decision_signal_types(child))
    return types


def _schema_for_extensions(
    document: dict[str, Any], schema: dict[str, Any]
) -> tuple[dict[str, Any], list[str]]:
    definitions = schema["$defs"]
    properties = definitions["CanonicalSignals"]["properties"]
    allowed_types = definitions["RuleNode"]["properties"]["type"]["enum"]
    builtins = {signal["type"] for signal in schema["x-vllm-sr"]["signals"]}
    builtins.update(allowed_types)
    extension_types: set[str] = set()
    errors: list[str] = []
    recipes = document.get("recipes")
    if not isinstance(recipes, list):
        return schema, errors
    for index, recipe in enumerate(recipes):
        if not isinstance(recipe, dict) or not isinstance(recipe.get("signals"), dict):
            continue
        decisions = recipe.get("decisions")
        referenced: set[str] = set()
        if isinstance(decisions, list):
            for decision in decisions:
                if isinstance(decision, dict):
                    referenced.update(_decision_signal_types(decision.get("rules")))
        for name in recipe["signals"].keys() - properties.keys():
            if (
                name not in builtins
                and name in referenced
                and re.fullmatch(r"[a-z][a-z0-9_]*", name)
            ):
                extension_types.add(name)
            else:
                errors.append(
                    f"recipes.{index}.signals.{name}: unknown collection must match a "
                    "signal type referenced by a decision in this recipe"
                )
    if not extension_types:
        return schema, sorted(errors)
    for name in sorted(extension_types):
        properties[name] = {
            "type": "array",
            "items": {
                "type": "object",
                "required": ["name"],
                "properties": {"name": {"type": "string", "minLength": 1}},
            },
        }
        allowed_types.append(name)
    return schema, sorted(errors)


def validate_config_structure(data: dict[str, Any]) -> list[str]:
    """Return stable JSON-Schema errors without applying Router semantics."""

    document = _normalise_scalar(copy.deepcopy(data))
    schema, extension_errors = _schema_for_extensions(document, schema_document())
    validator = _Validator(schema)
    errors = sorted(
        validator.iter_errors(document),
        key=lambda error: (
            tuple(str(part) for part in error.absolute_path),
            error.message,
        ),
    )
    rendered: list[str] = []
    for error in errors:
        path = ".".join(str(part) for part in error.absolute_path) or "config"
        if error.validator == "additionalProperties":
            unexpected = re.findall(r"'([^']+)'", error.message)
            if unexpected:
                rendered.extend(
                    f"{path}.{field}: {error.message}" for field in unexpected
                )
                continue
        rendered.append(f"{path}: {error.message}")
    return rendered + extension_errors
