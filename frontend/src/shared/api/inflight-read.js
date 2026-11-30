// Coalesce concurrent reads only. Completed responses are never cached, so a
// later explicit refresh always observes server changes and retries failures.
export function createInflightRead() {
  const pending = new Map();
  return (key, read) => {
    if (pending.has(key)) return pending.get(key);
    const request = Promise.resolve().then(read);
    pending.set(key, request);
    const clear = () => { if (pending.get(key) === request) pending.delete(key); };
    request.then(clear, clear);
    return request;
  };
}
