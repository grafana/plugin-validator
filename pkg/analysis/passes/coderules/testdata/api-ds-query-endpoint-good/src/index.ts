import { getDataSourceSrv } from "@grafana/runtime";

async function runQuery() {
  return getDataSourceSrv()
    .get("my-datasource")
    .then((datasource) => datasource.query({}));
}

// Converts a /api/ds/query response into frames.
/* The '/api/ds/query' format is described in the docs. */
export function toFrames(response: unknown) {
  return response; // same shape as `/api/ds/query`
}
