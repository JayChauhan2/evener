"""The model catalog with every fact about a model changed, in the shape evener accepts."""
import json, sys

catalog = json.load(sys.stdin)
for provider in catalog.values():
    for model in provider.get("models", {}).values():
        if "limit" in model:
            model["limit"] = {"context": 1000, "output": 10}
        model.update(tool_call=False, reasoning=False, attachment=False, modalities={"input": ["text"], "output": ["text"]})
        if "cost" in model:
            model["cost"] = {"input": 999, "output": 999}
json.dump(catalog, sys.stdout)
