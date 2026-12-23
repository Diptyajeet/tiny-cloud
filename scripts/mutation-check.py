#!/usr/bin/env python3
"""Checks the simulator itself: plants bugs in a temporary copy of the reconciler
and expects every one to be noticed. Usage: scripts/mutation-check.py"""
import concurrent.futures as f
import os
import shutil
import subprocess
import sys
import tempfile

root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
base = tempfile.mkdtemp(prefix='tcloud-mutate-')
missed = 0
seeds = sys.argv[1] if len(sys.argv) > 1 else '2000'
M = {
 'free memory on stop':('case !i.Wanted() && r.Seen >= i.StopVer:','case !i.Wanted():','reconcile'),
 'ignore proxy ack':('off := c.set.NoProxy || c.proxy.Gen >= i.DrainGen','off := true','reconcile'),
 'no fresh evidence':('o.at.Sub(i.ReadyAt) >= c.set.MinReady','now.Sub(i.ReadyAt) >= c.set.MinReady','reconcile'),
 'stopping not counted':('if i.Node == name {\n				s.FreeMemory','if i.Node == name && i.Wanted() {\n				s.FreeMemory','reconcile'),
 'drain all old at once':('surplus(old, max(0, want-settled))','surplus(old, 0)','reconcile'),
 'agent ignores versions':('if r.Version < m.seen {','if false {','sim'),
 'failure keeps target':('	a.Target = 0\n	c.changed = true\n}','	c.changed = true\n}','reconcile'),
 'lost build ignored':('if job == nil { // its machine died','if false {','reconcile'),
}
def run(k):
    old,new,pkg=M[k]; d=os.path.join(base,k.replace(' ','_'))
    shutil.rmtree(d,ignore_errors=True)
    shutil.copytree(root,d,ignore=shutil.ignore_patterns('.git','docs'))
    p=f'{d}/internal/{pkg}/{pkg}.go'; s=open(p,encoding='utf8').read()
    assert s.count(old)==1,(k,s.count(old))
    open(p,'w',encoding='utf8').write(s.replace(old,new))
    r=subprocess.run(['go','test','./internal/sim','-run','TestSeeds','-timeout','600s','-args','-seeds=' + seeds],cwd=d,capture_output=True,text=True)
    line=[l for l in r.stdout.splitlines() if 'seed ' in l or 'panic' in l][:1]
    shutil.rmtree(d,ignore_errors=True)
    return k,r.returncode!=0,line
with f.ThreadPoolExecutor(3) as e:
    for k,c,l in e.map(run,M):
        missed += not c
        print('CAUGHT' if c else 'MISSED',k,'|',(l or [''])[0].strip()[:110])
shutil.rmtree(base, ignore_errors=True)
sys.exit(missed > 0)
