// Exercise the pinned TypeScript OpfsDisk using local files as OPFS handles.
import fs from 'node:fs';
import path from 'node:path';
import {pathToFileURL} from 'node:url';
const [checkout, dir, offset] = process.argv.slice(2);
const {OpfsDisk} = await import(pathToFileURL(path.join(checkout,'js/core/opfs-disk.ts')));
const store = {
  async list(){return fs.readdirSync(dir)},
  async open(name,create){
    const p=path.join(dir,name);
    let fd;
    try { fd=fs.openSync(p,fs.constants.O_RDWR | (create?fs.constants.O_CREAT:0)); }
    catch(e){if(e.code==='ENOENT')e.name='NotFoundError'; throw e;}
    return {
      read(b,{at}){return fs.readSync(fd,b,0,b.length,at)},
      write(b,{at}){return fs.writeSync(fd,b,0,b.length,at)},
      getSize(){return fs.fstatSync(fd).size}, flush(){fs.fsyncSync(fd)}, close(){fs.closeSync(fd)},
    };
  },
  async remove(name){fs.rmSync(path.join(dir,name),{force:true})},
};
const d=await OpfsDisk.open(store,{name:'kwdisk:kwdata-v1'});
try {
  const b=new Uint8Array(5);
  await d.read(Number(offset),[b]);
  if(new TextDecoder().decode(b)!=='hello')throw Error('Go extent read mismatch');
  await d.write(Number(offset),[new TextEncoder().encode('world')]);
  const {state,done}=d.snapshotSeal();await done;
  console.log(JSON.stringify(state));
} finally {await d.close();}
