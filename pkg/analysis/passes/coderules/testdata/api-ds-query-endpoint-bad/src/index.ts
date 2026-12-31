async function runQuery() {
  return fetch('/api/ds/query', { method: 'POST' });
}

async function runQueryWithSubUrl(appSubUrl: string) {
  return fetch(`${appSubUrl}/api/ds/query?ds_type=test`, { method: 'POST' });
}
