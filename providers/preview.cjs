// Serve only the private, per-generation export directory on loopback.
const fs = require('node:fs')
const http = require('node:http')
const path = require('node:path')
const {once} = require('node:events')
const {randomBytes} = require('node:crypto')
const slot = require('./local-slot.cjs')

const mime = {'.html':'text/html; charset=utf-8','.css':'text/css','.js':'text/javascript',
  '.mjs':'text/javascript','.json':'application/json','.png':'image/png','.jpg':'image/jpeg',
  '.svg':'image/svg+xml','.webp':'image/webp','.woff2':'font/woff2','.ico':'image/x-icon'}

slot('preview',async directory => {
  fs.mkdirSync(directory,{mode:0o700})
  const prefix='/'+randomBytes(24).toString('hex')+'/'
  const server=http.createServer((req,res)=>{
    const reject=()=>res.writeHead(404).end()
    if (req.headers.host !== '127.0.0.1:'+server.address()?.port ||
        !['GET','HEAD'].includes(req.method) || !req.url.startsWith(prefix)) return reject()
    let fd
    try {
      const raw=decodeURIComponent(req.url.slice(prefix.length).split('?')[0])
      const parts=(raw.endsWith('/') || !raw ? raw+'index.html' : raw).split('/')
      if (parts.some(p=>!p || p.startsWith('.') || p.includes('\\'))) return reject()
      const name=path.join(directory,...parts)
      if (fs.realpathSync(name)!==name) return reject()
      fd=fs.openSync(name,fs.constants.O_RDONLY|fs.constants.O_NOFOLLOW|fs.constants.O_NONBLOCK)
      const st=fs.fstatSync(fd)
      if (!st.isFile() || st.nlink!==1) return reject()
      res.writeHead(200,{'Content-Type':mime[path.extname(name)]||'application/octet-stream',
        'Content-Length':st.size,'Cache-Control':'no-store','Referrer-Policy':'no-referrer',
        'X-Content-Type-Options':'nosniff'})
      if (req.method==='HEAD') return res.end()
      const stream=fs.createReadStream(name,{fd})
      fd=undefined
      res.once('close',()=>stream.destroy())
      stream.on('error',()=>res.destroy()).pipe(res)
    } catch { reject() }
    finally { if (fd!==undefined) fs.closeSync(fd) }
  })
  server.listen(0,'127.0.0.1')
  await once(server,'listening')
  return {
    connection:{directory,url:'http://127.0.0.1:'+server.address().port+prefix},
    alive:()=>server.listening,
    async close() {
      if (server.listening) {
        const closed=once(server,'close')
        server.close()
        server.closeAllConnections()
        await closed
      }
      fs.rmSync(directory,{recursive:true,force:true})
    }
  }
}).catch(()=>process.exitCode=1)
