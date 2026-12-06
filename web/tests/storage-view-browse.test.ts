import { describe, expect, it } from "vitest";
import { buildViewFilterExprs } from "@/views/data/view-browse/view-browse-utils";

describe("storage view browse workflows", () => {
  it("serializes empty filters with the current protobuf null enum", () => {
    expect(
      buildViewFilterExprs([
        { fieldName: "close", operator: "empty", valueType: 3 },
        { fieldName: "volume", operator: "not_empty", valueType: 3 }
      ])
    ).toEqual({
      group_logical: 0,
      groups: [
        {
          logical: 0,
          conds: [
            { column: "close", op: 1, values: [{ null_value: 1 }] },
            { column: "volume", op: 2, values: [{ null_value: 1 }] }
          ]
        }
      ]
    });
  });

  it("serializes series tag emptiness against the canonical empty tag", () => {
    expect(
      buildViewFilterExprs([
        { fieldName: "series_tag", operator: "empty", valueType: 1 },
        { fieldName: "series_tag", operator: "not_empty", valueType: 1 }
      ])
    ).toEqual({
      group_logical: 0,
      groups: [
        {
          logical: 0,
          conds: [
            { column: "series_tag", op: 1, values: [{ string_value: "" }] },
            { column: "series_tag", op: 2, values: [{ string_value: "" }] }
          ]
        }
      ]
    });
  });
});
