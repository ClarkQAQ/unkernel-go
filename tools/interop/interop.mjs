// Run through TestTypeScriptSnapshot with UNKERNEL_TS_SDK set.
import fs from "node:fs";
import { pathToFileURL } from "node:url";
const [sdk, action, file, distro, data] = process.argv.slice(2);
const {createKernel, encodeSnapshot, decodeSnapshot,openDistroDisk} = await import(pathToFileURL(sdk));
const disk = await openDistroDisk(distro, {sha256:"dc82c43f120ba8e0ff9444dc80da489519c8e97fcd9c979b99630e12f297046a"});
const vm = await createKernel({distro: disk, memoryMiB:128, ...(data ? {disks:[{kind:"file",path:data}]} : {}), ...(action === "read" ? {restore:decodeSnapshot(fs.readFileSync(file))} : {})});
try {
  if (action === "read") {
    const result = await vm.exec("/bin/cat",["/tmp/interop"]);
    if (result.exitCode !== 0 || result.stdout !== "go\n") throw Error(JSON.stringify(result));
  } else {
    const result = await vm.exec("/bin/sh",["-c","echo ts > /tmp/interop"]);
    if (result.exitCode !== 0) throw Error(JSON.stringify(result));
    await vm.snapshot({commit:s=>fs.writeFileSync(file,encodeSnapshot(s))});
  }
} finally {
  vm.stop();
  disk.close();
}
