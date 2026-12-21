// Pi-only Node socket transport and shared IPC client; the engine never loads this file, so it may reach node:net.
import { asError, HarnessIPCClient, type PiSocket, type PiSocketTransport } from './pi_ipc'

type NodeSocket = {
  write(data: string): unknown
  destroy(): unknown
  setEncoding(encoding: string): unknown
  on(event: string, listener: (arg: unknown) => void): unknown
  unref?: () => unknown
}

type NodeNetModule = {
  createConnection(path: string): NodeSocket
}

const wrapNodeSocket = (socket: NodeSocket): PiSocket => ({
  write: line => {
    socket.write(line)
  },
  close: () => {
    socket.destroy()
  },
  onData: listener => {
    socket.on('data', chunk => listener(String(chunk)))
  },
  onClose: listener => {
    let done = false
    const once = (reason?: Error): void => {
      if (done) return
      done = true
      listener(reason)
    }
    socket.on('error', error => once(asError(error)))
    socket.on('close', () => once())
  },
})

/** Transport backed by a lazy dynamic import of node:net, typed against a local structural interface. */
export const nodeSocketTransport: PiSocketTransport = {
  async connect(path) {
    const net = (await import('node:' + 'net')) as NodeNetModule
    return new Promise<PiSocket>((resolve, reject) => {
      const socket = net.createConnection(path)
      socket.setEncoding('utf8')
      socket.on('connect', () => {
        socket.unref?.()
        resolve(wrapNodeSocket(socket))
      })
      socket.on('error', error => reject(asError(error)))
    })
  },
}

let shared: HarnessIPCClient | undefined

/** The process-wide client every Pi extension shares, created on first use. */
export const defaultIPCClient = (): HarnessIPCClient => {
  shared ??= new HarnessIPCClient({ transport: nodeSocketTransport })
  return shared
}
