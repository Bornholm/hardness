// The examples of the demo: the files of web/examples, which the page copies
// into ~/examples. scripts/wasi-modules-test.mjs checks that the list matches
// the directory, and scripts/browser-test.mjs tests addExamples.
export const EXAMPLES = [
  "README.md",
  "sales.csv",
  "orders.json",
  "report.sh",
  "orders.sh",
  "query.sql",
  "sales.py",
  "simulate.py",
  "backup.sh",
];

// EXAMPLES_MARK is a file of the sandbox that says the examples were added,
// or that the user had a directory of their own. It is a file of the
// sandbox, not a key of localStorage, so that it is saved with the files: a
// reset deletes it with them, and it is never saved without the examples,
// since the store applies changes in order and saves everything again after
// a failed write. It is out of the home, which the Files panel shows.
export const EXAMPLES_MARK = "/home/.hardness-demo-examples";
const PARTIAL = "/home/.hardness-demo-examples-partial";

// addExamples copies the examples into dir with hardness, a HardnessWorker,
// unless they were added before or dir exists. fetchText(name) resolves to
// the text of a file. The files are written beside dir, then moved in
// place, so that a copy cut short leaves no half of dir: the next visit
// starts it again. It resolves to whether it copied them.
export async function addExamples(hardness, dir, fetchText) {
  const sh = async (script) => {
    const { exit_code, stderr } = await hardness.exec(script);
    if (exit_code !== 0) throw new Error(stderr.trim() || `exit ${exit_code}`);
  };
  if ((await hardness.exec(`test -e ${EXAMPLES_MARK}`)).exit_code === 0) return false;
  if ((await hardness.exec(`test -e '${dir}'`)).exit_code === 0) {
    await sh(`: > ${EXAMPLES_MARK}`);
    return false;
  }
  const files = await Promise.all(EXAMPLES.map(async (name) => [name, await fetchText(name)]));
  await sh(`rm -rf ${PARTIAL} && mkdir ${PARTIAL}`);
  for (const [name, text] of files) await hardness.writeFile(`${PARTIAL}/${name}`, text);
  await sh(`chmod +x ${PARTIAL}/*.sh && mv ${PARTIAL} '${dir}' && : > ${EXAMPLES_MARK}`);
  return true;
}
