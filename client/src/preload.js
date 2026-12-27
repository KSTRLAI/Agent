const { contextBridge, ipcRenderer } = require('electron');

contextBridge.exposeInMainWorld('updraft', {
  on: (handler) => ipcRenderer.on('event', (_event, type, data) => handler(type, data)),
  request: async (name, ...args) => {
    const { value, error } = await ipcRenderer.invoke('request', name, ...args);
    if (error) throw new Error(error);
    return value;
  },
});
