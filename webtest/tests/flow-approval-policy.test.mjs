import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from '../lib/load-app.mjs';

test('approval deadlines, terminal rejection and finalizer policies save as draft fields', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  app.evaluate(`switchView('flow');state.workflow={id:'approval-policy',projectId:'project-1',name:'Approval policy',status:'draft',version:1,sandboxProfileId:'local',nodes:[
    {id:'gate',name:'Approve repair',type:'approval',position:{x:20,y:30}},
    {id:'notify',name:'Notify result',type:'agent',agentId:'agent-1',position:{x:360,y:30}}
  ],edges:[{id:'gate-notify',source:'gate',target:'notify',when:'success'}]};state.selectedNode='gate';renderProperties()`);
  const seconds = app.document.querySelector('[data-p="approvalTimeoutSeconds"]');
  seconds.value = '300';
  seconds.dispatchEvent(new app.window.Event('input'));
  const timeoutAction = app.document.querySelector('[data-p="approvalTimeoutAction"]');
  timeoutAction.value = 'cancel';
  timeoutAction.dispatchEvent(new app.window.Event('input'));
  assert.equal(app.evaluate(`state.workflow.nodes[0].approvalTimeoutSeconds`), 300);
  assert.equal(app.evaluate(`state.workflow.nodes[0].approvalTimeoutAction`), 'cancel');
  assert.equal(app.evaluate(`state.workflow.nodes[0].onRejected`), 'cancel');

  app.evaluate(`state.selectedNode='notify';renderProperties()`);
  const finalizer = app.document.querySelector('[data-p="runPolicy"]');
  finalizer.checked = true;
  finalizer.dispatchEvent(new app.window.Event('input'));
  assert.equal(app.evaluate(`state.workflow.nodes[1].runPolicy`), 'always');

  const gate = app.evaluate(`agentGatesForSave([{id:'pr-checks',name:'PR Checks',mode:'command',commands:['exit 75'],executionScope:'run',onFailure:'loop',inconclusiveExitCode:75,onInconclusive:'human'}])[0]`);
  assert.equal(gate.inconclusiveExitCode, 75);
  assert.equal(gate.onInconclusive, 'human');

  app.router.put('/api/workflows', call => ({ status: 200, body: { ...call.body, revision: 2 } }));
  await app.evaluate('saveWorkflow()');
  const save = app.router.calls.find(call => call.path === '/api/workflows' && call.method === 'PUT');
  assert.equal(save.body.nodes[0].approvalTimeoutSeconds, 300);
  assert.equal(save.body.nodes[0].onRejected, 'cancel');
  assert.equal(save.body.nodes[1].runPolicy, 'always');
  assert.equal(app.router.calls.some(call => String(call.path).includes('/publish')), false);
});
