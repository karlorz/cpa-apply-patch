import base64,ctypes,json,sys
from pathlib import Path
lib=ctypes.CDLL(str(Path(sys.argv[1])))
class Buffer(ctypes.Structure):
    _fields_=[("ptr",ctypes.c_void_p),("len",ctypes.c_size_t)]
lib.cliproxyPluginCall.argtypes=[ctypes.c_char_p,ctypes.c_void_p,ctypes.c_size_t,ctypes.POINTER(Buffer)]
lib.cliproxyPluginCall.restype=ctypes.c_int
lib.cliproxyPluginFree.argtypes=[ctypes.c_void_p,ctypes.c_size_t]
lib.cliproxyPluginFree.restype=None
def call(method,request):
    payload=json.dumps(request,ensure_ascii=False,separators=(",",":")).encode()
    b=ctypes.create_string_buffer(payload)
    out=Buffer()
    rc=lib.cliproxyPluginCall(method.encode(),ctypes.cast(b,ctypes.c_void_p),len(payload),ctypes.byref(out))
    assert out.ptr and out.len
    try:
        raw=ctypes.string_at(out.ptr,out.len)
        return rc,json.loads(raw)
    finally:
        lib.cliproxyPluginFree(out.ptr,out.len)
cfg=b'enabled: true\nbackend_kimi: true\nkimi_agent_message_reject_lossy: true\n'
def register(schema):
    return call('plugin.register',{'config_yaml':base64.b64encode(cfg).decode(),'schema_version':schema})
rc,e=register(1)
assert rc!=0 and not e['ok']
print('PASS legacy schema 1 refuses explicit strict mode')
rc,e=register(16)
assert rc==0 and e['ok'] and e['result']['schema_version']==2
print('PASS host schema 16 negotiates plugin schema 2')
def req(part,stream=False,model='kimi-k3.1-pro(max)'):
    body={'model':model,'input':[{'type':'agent_message','author':'syn-agent','recipient':'syn-main','content':[part]}]}
    encoded=base64.b64encode(json.dumps(body,ensure_ascii=False,separators=(",",":")).encode()).decode()
    return call('request.intercept_after',{'SourceFormat':'openai-response','ToFormat':'openai-response','RequestedModel':model,'Model':model,'Stream':stream,'Body':encoded})
def block(marker,stream):
    rc,e=req({'type':'encrypted_content','encrypted_content':marker},stream)
    assert rc==0 and e['ok']
    r=e['result']; assert r['Terminate'] is True and r['TerminateScope']=='request' and r['StatusCode']==422 and not r.get('Body')
    assert r['ResponseHeaders']['Content-Type']==['application/json']
    assert r['ResponseHeaders']['Cache-Control']==['no-store']
    data=base64.b64decode(r['ResponseBody'])
    d=json.loads(data); assert d['error']['code']=='kimi_agent_context_not_supported'
    assert d['error']['reason']=='unverified_encrypted_content'
    assert marker.encode() not in data and b'syn-agent' not in data
    return r
p=block('SYNTHETIC_PLAINTEXT_77',False); opaque=block('SYNTHETIC_OPAQUE_88',False)
assert p==opaque
print('PASS exact wire identical plaintext/opaque refusal, no raw payload echo')
assert block('SYNTHETIC_PLAINTEXT_77',True)==p
print('PASS identical stream/nonstream refusal')
rc,e=req({'type':'input_text','text':'  任務\nSYNTHETIC_SAFE  '})
assert rc==0 and e['ok'] and not e['result'].get('Terminate')
b=json.loads(base64.b64decode(e['result']['Body']))
assert b['input'][0]['content'][1]['text']=='  任務\nSYNTHETIC_SAFE  '
print('PASS typed plaintext retained exactly through native C call')
rc,e=req({'type':'encrypted_content','encrypted_content':'SYNTHETIC_NONKIMI'},False,'gpt-6.1-sol')
assert rc==0 and e['ok'] and not e['result'].get('Terminate')
print('PASS non-Kimi not terminated')
