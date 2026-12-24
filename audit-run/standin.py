# A local stand-in for the outbound proxy. It never forwards anything.
#   standin.py PORT LOG refuse|wrong
# refuse: every CONNECT gets 403. wrong: TLS is answered here, under a throwaway CA that only
# the test process is told to trust, with well-formed but wrong replies.
import http.server, json, os, ssl, subprocess, sys, threading
port, logpath, mode = int(sys.argv[1]), sys.argv[2], sys.argv[3]
here = os.path.dirname(os.path.abspath(logpath)) + '/ca'
os.makedirs(here, exist_ok=True)
log = open(logpath, 'a', buffering=1)
lock = threading.Lock()
def sh(*a): subprocess.run(a, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
if not os.path.exists(here + '/ca.pem'):
    sh('openssl','req','-x509','-newkey','rsa:2048','-nodes','-keyout',here+'/ca.key','-out',here+'/ca.pem','-days','2','-subj','/CN=throwaway')
def cert(host):
    c = f'{here}/{host}.pem'
    with lock:
        if not os.path.exists(c):
            open(f'{here}/{host}.ext','w').write(f'subjectAltName=DNS:{host}\n')
            sh('openssl','req','-newkey','rsa:2048','-nodes','-keyout',f'{here}/{host}.key','-out',f'{here}/{host}.csr','-subj',f'/CN={host}'[:60])
            sh('openssl','x509','-req','-in',f'{here}/{host}.csr','-CA',here+'/ca.pem','-CAkey',here+'/ca.key','-CAcreateserial','-days','2','-extfile',f'{here}/{host}.ext','-out',c+'.tmp')
            os.rename(c+'.tmp', c)
    return c, f'{here}/{host}.key'
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    host = ''
    def do_CONNECT(self):
        self.host = self.path.rsplit(':',1)[0]
        if mode == 'refuse':
            log.write(f'CONNECT {self.path}\n'); self.send_error(403); self.close_connection = True; return
        try: c, k = cert(self.host)
        except Exception as e:
            log.write(f'CONNECT {self.path} nocert {e}\n'); self.send_error(403); self.close_connection = True; return
        self.send_response(200); self.end_headers()
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); ctx.load_cert_chain(c, k)
        try: self.connection = ctx.wrap_socket(self.connection, server_side=True)
        except Exception as e:
            log.write(f'CONNECT {self.path} tls {e}\n'); self.close_connection = True; return
        self.rfile = self.connection.makefile('rb', -1); self.wfile = self.connection.makefile('wb', 0)
        self.close_connection = False
    def answer(self):
        n = int(self.headers.get('Content-Length') or 0); self.rfile.read(n)
        log.write(f'{self.command} {self.host}\n')
        if mode == 'refuse': code, body = 403, {}
        elif self.host == 'models.dev':
            code, body = 200, json.load(open(os.path.dirname(os.path.abspath(logpath))+'/catalog.json'))
        else:
            code, body = 200, {'object':'list','has_more':False,'data':[{'id':'an-unrelated-model','object':'model','type':'model','display_name':'x','created_at':'2026-01-01T00:00:00Z'}],
                               'models':[{'name':'models/an-unrelated-model','supportedGenerationMethods':['generateContent']}],'publisherModels':[]}
        b = json.dumps(body).encode()
        self.send_response(code); self.send_header('Content-Type','application/json'); self.send_header('Content-Length', str(len(b))); self.end_headers(); self.wfile.write(b)
    do_GET = do_POST = do_HEAD = do_PUT = answer
    def log_message(self, *a): pass
http.server.ThreadingHTTPServer(('127.0.0.1', port), H).serve_forever()
