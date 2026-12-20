import {escapeHTML} from '../markdown.js';

export function contextField(kind, record) {
  const key = [kind, record?.id].filter(Boolean).join('.');
  return `<div class="form-group">
    <label for="${kind}-paths">Дополнительные папки и файлы</label>
    <textarea id="${kind}-paths" name="context_paths" class="mono-input" rows="3"
      data-context-key="${escapeHTML(key)}" placeholder="~/project-b&#10;~/docs/spec.md">${escapeHTML((record?.context_paths || []).join('\n'))}</textarea>
    <small>По одному пути на строку или через запятую. Для файла агент получает доступ к его папке.</small>
  </div>`;
}

export function contextPaths(fd) {
  return String(fd.get('context_paths') || '').split(/[\n,]/).map(p => p.trim()).filter(Boolean);
}

export function workspacePaths(record) {
  const paths = [record.cwd, ...(record.context_paths || [])].filter(Boolean);
  const files = new Set(record.focus_files);
  const names = paths.map(path => path.split('/').pop() || '/');
  const counts = new Map();
  for (const name of names) counts.set(name, (counts.get(name) || 0) + 1);
  const labels = paths.map((path, i) => {
    const name = names[i];
    const depth = files.has(path) || counts.get(name) > 1 ? 2 : 1;
    const label = path.split('/').slice(-depth).join('/') || '/';
    return `<span dir="auto" title="${escapeHTML(path)}">${escapeHTML(label)}</span>`;
  });
  return `<span class="workspace-paths" title="${escapeHTML(paths.join('\n'))}">${labels.join('')}</span>`;
}
